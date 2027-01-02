package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/rbac"
)

// FleetConnectionOptions are the settings of the connection work of the
// cleanup job. With no Grants, no server on a connection is stopped after a
// grant removal and no connection is probed; the reconcile still runs.
type FleetConnectionOptions struct {
	// Grants reads the fleet_connections grant with no cache.
	Grants fleet.TxGrantReader
	// Connections runs the health probes. nil: no probe.
	Connections *fleet.ConnectionAdmin
	// Budget is the time of the connection work in one run
	// (FLEET_CONNECTION_JOB_BUDGET). Each of its three parts gets one third
	// (budgetParts). Zero means no limit.
	Budget time.Duration
	// StopsPerRun is FLEET_CONNECTION_STOPS_PER_RUN: the calls of all lanes
	// together of the stops after a grant removal in one run, and the same
	// again for the reconcile. Zero means no limit.
	StopsPerRun int
	// ProbesPerRun is FLEET_CONNECTION_PROBES_PER_RUN.
	ProbesPerRun int
	// Workers is FLEET_CONNECTION_JOB_CONCURRENCY: the connections that have
	// a call at the same time.
	Workers int
	// CallTimeout is FLEET_CONNECTION_JOB_CALL_TIMEOUT: the time of each
	// plugin call of the connection work (stop, state, list and probe). One
	// call of a lane gets rowPluginCalls of it. Zero means no limit.
	CallTimeout time.Duration
	// ProbeAge is FLEET_CONNECTION_PROBE_AGE: the age of the stored health
	// after which a connection is probed again. Zero means five minutes.
	ProbeAge time.Duration
	// WriteTimeout is FLEET_CONNECTION_RESULT_WRITE_TIMEOUT: the time of each
	// write after a plugin call (a failed stop, a turn). Zero means two
	// seconds.
	WriteTimeout time.Duration
	// FailureMemory is FLEET_CONNECTION_FAILURE_MEMORY. Zero means one hour.
	FailureMemory time.Duration
}

func (o FleetConnectionOptions) probeAge() time.Duration {
	if o.ProbeAge > 0 {
		return o.ProbeAge
	}
	return 5 * time.Minute
}

func (o FleetConnectionOptions) writeTimeout() time.Duration {
	if o.WriteTimeout > 0 {
		return o.WriteTimeout
	}
	return 2 * time.Second
}

func (o FleetConnectionOptions) lanes(calls int) laneSettings {
	return laneSettings{workers: o.Workers, callTimeout: o.CallTimeout, calls: calls}
}

// book returns the turns of one part, kept in the database.
func (o FleetConnectionOptions) book(pool *db.Pool, part string) turnBook {
	memory := o.FailureMemory
	if memory <= 0 {
		memory = time.Hour
	}
	return dbTurns{pool: pool, part: part, memory: memory, write: o.writeTimeout()}
}

// budgetParts is the number of parts of the connection work; each gets
// Budget/budgetParts.
const budgetParts = 3

// partEnds returns the end of each part of a run that starts at start:
// part i ends at start + (i+1) * budget/budgetParts. A part that runs past
// its end (the writes after a call) takes the time from the next part, so
// the run ends at start + budget plus the writes of the last part.
func partEnds(start time.Time, budget time.Duration) [budgetParts]time.Time {
	var out [budgetParts]time.Time
	for i := range out {
		out[i] = start.Add(time.Duration(i+1) * (budget / budgetParts))
	}
	return out
}

// sweepConnections is the connection work of one run, after the work of the
// platform default: the stops after a grant removal, the reconcile of each
// connection, and the health probes. Each part gets one third of the budget,
// so no part uses the time of another. Inside a part the calls run in lanes
// (runLanes): one connection has at most one call, a tenant at most half of
// the workers while another tenant waits, and a connection that fails leaves
// the run and comes after the others in the next runs on every host. Each
// row gets at most one stop in a run. Work that the budget cuts off waits
// for the next run: each query starts from the rows.
func sweepConnections(ctx context.Context, pool *db.Pool, m *fleet.Manager, o FleetConnectionOptions) error {
	tenants, err := shuffledTenantIDs(ctx, pool)
	if err != nil {
		return fmt.Errorf("fleet connections: %w", err)
	}
	ends := partEnds(time.Now(), o.Budget)
	tried := newRowSet()
	stopErr := runPart(ctx, o.Budget, ends[0], func(ctx context.Context) error {
		return stopRevokedConnections(ctx, pool, m, tenants, o, tried)
	})
	reconcileErr := runPart(ctx, o.Budget, ends[1], func(ctx context.Context) error {
		return reconcileConnections(ctx, pool, m, tenants, o, tried)
	})
	probeErr := runPart(ctx, o.Budget, ends[2], func(ctx context.Context) error {
		return probeConnections(ctx, pool, tenants, o)
	})
	return errors.Join(stopErr, reconcileErr, probeErr)
}

// runPart runs one part of the connection work until end. With no budget it
// has no end.
func runPart(ctx context.Context, budget time.Duration, end time.Time, fn func(context.Context) error) error {
	if budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end)
		defer cancel()
	}
	return fn(ctx)
}

// rowSet holds the rows that got a stop in this run.
type rowSet struct {
	mu  sync.Mutex
	ids map[int64]bool
}

func newRowSet() *rowSet { return &rowSet{ids: map[int64]bool{}} }

// add records id and reports whether it was new.
func (s *rowSet) add(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids[id] {
		return false
	}
	s.ids[id] = true
	return true
}

func (s *rowSet) has(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ids[id]
}

// stopRevokedConnections stops the servers on the connections of projects
// whose fleet_connections grant is off. For each project a transaction takes
// the project lock, reads the grant again with no cache, and lists the rows
// on a connection whose server can run; after the commit each row is stopped
// (by its reference or by its label). A start after the removal is refused
// under the same lock. A pending row whose start can still run is not in the
// list; the next run handles it.
func stopRevokedConnections(ctx context.Context, pool *db.Pool, m *fleet.Manager, tenants []int64, o FleetConnectionOptions, tried *rowSet) error {
	if o.Grants == nil {
		return nil
	}
	var (
		lanes []lane
		errs  []error
	)
	for _, tenant := range tenants {
		if ctx.Err() != nil {
			break
		}
		tctx := db.WithTenant(ctx, tenant)
		var projects []int64
		if err := pool.Q(tctx, func(tx pgx.Tx) error {
			var err error
			projects, err = sqlcgen.New(tx).ListProjectsWithConnectionAllocations(tctx)
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("fleet connections: tenant %d: %w", tenant, err))
			continue
		}
		for _, project := range projects {
			rows, err := revokedRows(tctx, pool, o.Grants, tenant, project, m.StaleRowAge())
			if err != nil {
				errs = append(errs, fmt.Errorf("fleet connections: project %d: %w", project, err))
				continue
			}
			lanes = append(lanes, stopLanes(tctx, pool, m, o, tenant, project, rows, tried)...)
		}
	}
	errs = append(errs, runLanes(ctx, lanes, o.lanes(o.StopsPerRun), o.book(pool, partStop)))
	return errors.Join(errs...)
}

// stopLanes makes one lane for the rows of each connection, in the order of
// the rows.
func stopLanes(ctx context.Context, pool *db.Pool, m *fleet.Manager, o FleetConnectionOptions, tenant, project int64, rows []sqlcgen.ListConnectionAllocationsOfProjectRow, tried *rowSet) []lane {
	var order []int64
	byConn := map[int64][]sqlcgen.ListConnectionAllocationsOfProjectRow{}
	for _, r := range rows {
		if r.ConnectionID == nil {
			continue
		}
		conn := *r.ConnectionID
		if _, ok := byConn[conn]; !ok {
			order = append(order, conn)
		}
		byConn[conn] = append(byConn[conn], r)
	}
	lanes := make([]lane, 0, len(order))
	for _, conn := range order {
		connRows := byConn[conn]
		lanes = append(lanes, lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
			var errs []error
			for _, r := range connRows {
				slog.InfoContext(ctx, "fleet connections: stop a server after the grant removal", "allocation_id", r.ID, "project_id", project, "connection_id", conn)
				err := stopRow(ctx, pool, m, o, tenant, conn, r.ID, call, tried, false)
				if laneEnded(err) {
					break
				}
				if err != nil {
					errs = append(errs, err)
				}
				if endsLane(err) {
					break
				}
			}
			return errors.Join(errs...)
		}})
	}
	return lanes
}

// laneEnded reports the end of the calls of a lane with no call: its share
// or the calls of the part are made, or the part has ended.
func laneEnded(err error) bool {
	return errors.Is(err, errLaneFull) || errors.Is(err, errPartEnded)
}

// endsLane reports an error after which the lane makes no more calls in
// this run: the part ended, the connection is busy, or it does not answer in
// time. After another failed stop, the next row is tried.
func endsLane(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, fleet.ErrConnectionBusy) || errors.Is(err, fleet.ErrConnectionTimeout) ||
		errors.Is(err, fleet.ErrConnectionUnreachable)
}

// stopRow stops the server of one row in one call, once in a run. A row that
// this host cannot stop, or whose start is still in progress, is skipped. A
// stop that reached the plugin and failed is counted on the row.
//
// With askState the plugin is first asked for the state of the server, in
// the same call of the lane, and the stop runs only when the server has
// ended or is not found.
func stopRow(ctx context.Context, pool *db.Pool, m *fleet.Manager, o FleetConnectionOptions, tenant, conn, id int64, call laneCall, tried *rowSet, askState bool) error {
	if tried.has(id) {
		return nil
	}
	stopped := false
	var callCtx context.Context
	err := call(func(cctx context.Context) error {
		callCtx = cctx
		cctx = db.WithTenant(cctx, tenant)
		if askState {
			status, err := m.ServerStatus(cctx, fleet.AllocationID(id))
			if err != nil && !errors.Is(err, fleet.ErrNotFound) {
				return err
			}
			if err == nil && !status.IsTerminal() {
				return nil
			}
		}
		stopped = true
		tried.add(id)
		return m.Deallocate(cctx, fleet.AllocationID(id))
	})
	switch {
	case laneEnded(err):
		return err
	case !stopped && (err == nil || errors.Is(err, fleet.ErrUnsupported)):
		return nil
	case !stopped:
		// A state call that failed at the plugin moves the row back in the
		// order, so the rows behind it get their turn.
		if fleet.JobPluginCallFailed(callCtx) {
			recordRowCallFailure(ctx, pool, o.writeTimeout(), tenant, id)
		}
		return fmt.Errorf("fleet connections: state of allocation %d: %w", id, err)
	case err == nil || skipRow(err):
		return nil
	}
	// Counted also when the end of the part cut the stop: the stop reached
	// the plugin and did not end the server in time. A stop whose plugin call
	// worked is no failed stop, also when a database step after it failed.
	if fleet.JobPluginCallFailed(callCtx) {
		recordStopFailure(ctx, pool, o.writeTimeout(), tenant, conn, id)
	}
	return fmt.Errorf("fleet connections: stop allocation %d: %w", id, err)
}

// recordRowCallFailure sets the time of the last failed job call on the row,
// with no count, so the row comes after the others of its connection.
func recordRowCallFailure(ctx context.Context, pool *db.Pool, write time.Duration, tenant, id int64) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), write)
	defer cancel()
	wctx = db.WithTenant(wctx, tenant)
	if err := pool.Q(wctx, func(tx pgx.Tx) error { return sqlcgen.New(tx).RecordAllocationCallFailure(wctx, id) }); err != nil {
		slog.WarnContext(ctx, "fleet connections: the failed state call cannot be stored", "allocation_id", id, "error", err)
	}
}

// skipRow reports a stop error that leaves the row for later with no call
// to the plugin: the start is still in progress, or this host cannot stop
// the row (the operator release handles it).
func skipRow(err error) bool {
	if errors.Is(err, fleet.ErrStartInProgress) {
		return true
	}
	_, refused := fleet.StopRefusalText(err)
	return refused
}

// recordStopFailure counts a failed stop on the row, and logs the connection
// and the count. After FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS failed
// stops, a platform admin may release the row if one more stop fails.
func recordStopFailure(ctx context.Context, pool *db.Pool, write time.Duration, tenant, conn, id int64) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), write)
	defer cancel()
	wctx = db.WithTenant(wctx, tenant)
	var failures int32
	err := pool.Q(wctx, func(tx pgx.Tx) error {
		var err error
		failures, err = sqlcgen.New(tx).RecordAllocationStopFailure(wctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // released since the read
		}
		return err
	})
	if err != nil {
		slog.ErrorContext(ctx, "fleet connections: the failed stop cannot be counted", "allocation_id", id, "error", err)
		return
	}
	slog.WarnContext(ctx, "fleet connections: a stop on a connection failed", "tenant_id", tenant, "connection_id", conn, "allocation_id", id, "failed_stops", failures)
}

// revokedRows returns the rows to stop of one project: none while the grant
// is on. A grant read with no lock skips a granted project; a project that
// is not granted is read again under the project lock, so a start that
// commits after the list is refused, and a start that committed before is
// in the list.
func revokedRows(ctx context.Context, pool *db.Pool, grants fleet.TxGrantReader, tenant, project int64, staleAge time.Duration) ([]sqlcgen.ListConnectionAllocationsOfProjectRow, error) {
	var granted bool
	if err := pool.Q(ctx, func(tx pgx.Tx) error {
		var err error
		granted, err = grants.FeatureGrantedTx(ctx, tx, tenant, project, rbac.FeatureFleetConnections)
		return err
	}); err != nil || granted {
		return nil, err
	}
	var rows []sqlcgen.ListConnectionAllocationsOfProjectRow
	err := pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.LockProjectForAllocationCap(ctx, project); err != nil {
			return err
		}
		granted, err := grants.FeatureGrantedTx(ctx, tx, tenant, project, rbac.FeatureFleetConnections)
		if err != nil || granted {
			return err
		}
		rows, err = q.ListConnectionAllocationsOfProject(ctx, sqlcgen.ListConnectionAllocationsOfProjectParams{ProjectID: project, StaleAge: interval(staleAge)})
		return err
	})
	return rows, err
}

// reconcileConnections makes the rows on each connection and the servers of
// the connection agree, as reconcileServers does for the platform default.
// A connection whose servers cannot be listed leaves the run: its rows never
// end on a failed list.
func reconcileConnections(ctx context.Context, pool *db.Pool, m *fleet.Manager, tenants []int64, o FleetConnectionOptions, tried *rowSet) error {
	var (
		lanes []lane
		errs  []error
	)
	for _, tenant := range tenants {
		if ctx.Err() != nil {
			break
		}
		tctx := db.WithTenant(ctx, tenant)
		var conns []sqlcgen.ListConnectionsWithLiveAllocationsRow
		if err := pool.Q(tctx, func(tx pgx.Tx) error {
			var err error
			conns, err = sqlcgen.New(tx).ListConnectionsWithLiveAllocations(tctx)
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("fleet connections: tenant %d: %w", tenant, err))
			continue
		}
		for _, c := range conns {
			lanes = append(lanes, lane{tenant: tenant, conn: c.ID, run: func(call laneCall) error {
				return reconcileConnection(tctx, pool, m, o, tenant, c, call, tried)
			}})
		}
	}
	errs = append(errs, runLanes(ctx, lanes, o.lanes(o.StopsPerRun), o.book(pool, partReconcile)))
	return errors.Join(errs...)
}

func reconcileConnection(ctx context.Context, pool *db.Pool, m *fleet.Manager, o FleetConnectionOptions, tenant int64, c sqlcgen.ListConnectionsWithLiveAllocationsRow, call laneCall, tried *rowSet) error {
	var servers []fleet.RunningServer
	err := call(func(cctx context.Context) error {
		var err error
		servers, err = m.ConnectionServers(db.WithTenant(cctx, tenant), c.ProjectID, c.ID)
		if errors.Is(err, fleet.ErrUnsupported) {
			// With no server list, each row is asked for its own state.
			servers, err = nil, nil
		}
		return err
	})
	if laneEnded(err) {
		return nil
	}
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "fleet connections: the servers of a connection cannot be listed; its rows stay", "connection_id", c.ID, "error", err)
		}
		return fmt.Errorf("fleet connections: list the servers of connection %d: %w", c.ID, err)
	}
	running := make(map[string]bool, len(servers))
	labels := make([]string, 0, len(servers))
	for _, s := range servers {
		running[s.BackendRef] = !s.Status.IsTerminal()
		labels = append(labels, s.Label)
	}
	var rows []sqlcgen.ListConnectionAllocationsToCheckRow
	ended := map[string]int64{}
	if err := pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		var err error
		if rows, err = q.ListConnectionAllocationsToCheck(ctx, sqlcgen.ListConnectionAllocationsToCheckParams{ConnectionID: &c.ID, StaleAge: interval(m.StaleRowAge())}); err != nil || len(labels) == 0 {
			return err
		}
		found, err := q.ListConnectionEndedAllocationLabels(ctx, sqlcgen.ListConnectionEndedAllocationLabelsParams{ConnectionID: &c.ID, Labels: labels})
		for _, r := range found {
			ended[r.Label] = r.ID
		}
		return err
	}); err != nil {
		return err
	}
	var errs []error
	// keep records a failed call and reports whether the lane goes on.
	keep := func(err error) bool {
		if laneEnded(err) {
			return false
		}
		if err != nil {
			errs = append(errs, err)
		}
		return !endsLane(err)
	}
	for _, r := range rows {
		if running[r.BackendRef] && r.Status != fleet.StatusFailed.String() {
			continue
		}
		if tried.has(r.ID) {
			continue // the stop part stopped it in this run
		}
		if !keep(endGoneRow(ctx, pool, m, o, tenant, c.ID, r, call, tried)) {
			return errors.Join(errs...)
		}
	}
	for _, s := range servers {
		id, ok := ended[s.Label]
		if !ok || !tried.add(id) {
			continue
		}
		slog.WarnContext(ctx, "fleet connections: stop a server whose allocation has ended", "allocation_id", id, "connection_id", c.ID)
		err := call(func(cctx context.Context) error {
			return m.StopRowServer(db.WithTenant(cctx, tenant), fleet.AllocationID(id), s.BackendRef)
		})
		if err != nil && !laneEnded(err) {
			err = fmt.Errorf("fleet connections: stop the server of ended allocation %d: %w", id, err)
		}
		if !keep(err) {
			break
		}
	}
	return errors.Join(errs...)
}

// endGoneRow ends the row of a server that is gone, that never started, or
// that an earlier stop left on, as endGoneServer does for the platform
// default. A list can miss a server, so the plugin is asked for the state of
// this one first, in the same call of the lane as the stop: the work on one
// row is one call.
func endGoneRow(ctx context.Context, pool *db.Pool, m *fleet.Manager, o FleetConnectionOptions, tenant, conn int64, r sqlcgen.ListConnectionAllocationsToCheckRow, call laneCall, tried *rowSet) error {
	askState := r.Status != fleet.StatusPending.String() && r.Status != fleet.StatusFailed.String()
	return stopRow(ctx, pool, m, o, tenant, conn, r.ID, call, tried, askState)
}

// probeConnections tests the live connections whose health is older than
// the probe age or not known, oldest first in each tenant, of the projects
// with the grant, at most ProbesPerRun in one run. A test that does not pass
// is a failure of the probe part.
func probeConnections(ctx context.Context, pool *db.Pool, tenants []int64, o FleetConnectionOptions) error {
	if o.Connections == nil || o.Grants == nil || o.ProbesPerRun <= 0 {
		return nil
	}
	var (
		lanes []lane
		errs  []error
	)
	left := o.ProbesPerRun
	for _, tenant := range tenants {
		if ctx.Err() != nil || left <= 0 {
			break
		}
		tctx := db.WithTenant(ctx, tenant)
		var conns []sqlcgen.ListConnectionsToProbeRow
		if err := pool.Q(tctx, func(tx pgx.Tx) error {
			var err error
			conns, err = sqlcgen.New(tx).ListConnectionsToProbe(tctx, sqlcgen.ListConnectionsToProbeParams{
				CheckedBefore: pgtype.Timestamptz{Time: time.Now().Add(-o.probeAge()), Valid: true},
				RowLimit:      int32(min(left, 1000)), // #nosec G115 -- bounded
			})
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("fleet connections: tenant %d: %w", tenant, err))
			continue
		}
		for _, c := range conns {
			if ctx.Err() != nil || left <= 0 {
				break
			}
			granted, err := grantedNow(tctx, pool, o.Grants, tenant, c.ProjectID)
			if err != nil {
				errs = append(errs, err)
			}
			if err != nil || !granted {
				continue
			}
			left--
			lanes = append(lanes, lane{tenant: tenant, conn: c.ID, run: func(call laneCall) error {
				err := call(func(cctx context.Context) error {
					return o.Connections.ProbeConnection(cctx, tenant, c.ProjectID, c.ID, o.CallTimeout)
				})
				// A test that did not pass is stored as the health and counted
				// as a failure of the part by runLane; it is no error of the job.
				if err == nil || laneEnded(err) || fleet.PluginCallFailed(err) {
					return nil
				}
				return fmt.Errorf("fleet connections: probe connection %d: %w", c.ID, err)
			}})
		}
	}
	errs = append(errs, runLanes(ctx, lanes, o.lanes(o.ProbesPerRun), o.book(pool, partProbe)))
	return errors.Join(errs...)
}

func grantedNow(ctx context.Context, pool *db.Pool, grants fleet.TxGrantReader, tenant, project int64) (bool, error) {
	var granted bool
	err := pool.Q(ctx, func(tx pgx.Tx) error {
		var err error
		granted, err = grants.FeatureGrantedTx(ctx, tx, tenant, project, rbac.FeatureFleetConnections)
		return err
	})
	return granted, err
}
