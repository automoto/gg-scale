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
	// (FLEET_CONNECTION_JOB_BUDGET). Zero means no limit.
	Budget time.Duration
	// StopsPerRun is FLEET_CONNECTION_STOPS_PER_RUN. Zero means no limit.
	StopsPerRun int
	// ProbesPerRun is FLEET_CONNECTION_PROBES_PER_RUN.
	ProbesPerRun int
	// ProbeConcurrency is FLEET_CONNECTION_PROBE_CONCURRENCY: the calls on
	// connections that run at the same time, probes and server lists.
	ProbeConcurrency int
	// ProbeTimeout is FLEET_CONNECTION_PROBE_TIMEOUT: the time of one probe
	// and of one server list of a connection.
	ProbeTimeout time.Duration
	// ProbeAge is FLEET_CONNECTION_PROBE_AGE: the age of the stored health
	// after which a connection is probed again. Zero means five minutes.
	ProbeAge time.Duration
}

func (o FleetConnectionOptions) probeAge() time.Duration {
	if o.ProbeAge > 0 {
		return o.ProbeAge
	}
	return 5 * time.Minute
}

// sweepConnections is the connection work of one run, after the work of the
// platform default: the stops after a grant removal, the reconcile of each
// connection, and the health probes, all inside the budget. Work that the
// budget cuts off waits for the next run: each query starts from the rows.
// Each read is in a transaction of one tenant; the tenants come in a random
// order, so a slow tenant does not take every run.
func sweepConnections(ctx context.Context, pool *db.Pool, m *fleet.Manager, o FleetConnectionOptions) error {
	if o.Budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Budget)
		defer cancel()
	}
	tenants, err := shuffledTenantIDs(ctx, pool)
	if err != nil {
		return fmt.Errorf("fleet connections: %w", err)
	}
	stopErr := stopRevokedConnections(ctx, pool, m, tenants, o.Grants, o.StopsPerRun)
	reconcileErr := reconcileConnections(ctx, pool, m, tenants, o)
	probeErr := probeConnections(ctx, pool, tenants, o)
	return errors.Join(stopErr, reconcileErr, probeErr)
}

// stopRevokedConnections stops the servers on the connections of projects
// whose fleet_connections grant is off. For each project, one at a time in
// id order, a transaction takes the project lock, reads the grant again with
// no cache, and lists the rows on a connection that are not released; after
// the commit each row with a backend reference is stopped. A row with no
// reference is a start in progress, which the next run handles: a start
// after the removal is refused under the same lock. At most maxStops stops
// run in one run.
func stopRevokedConnections(ctx context.Context, pool *db.Pool, m *fleet.Manager, tenants []int64, grants fleet.TxGrantReader, maxStops int) error {
	if grants == nil {
		return nil
	}
	stops := 0
	var errs []error
	for _, tenant := range tenants {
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
			if ctx.Err() != nil || (maxStops > 0 && stops >= maxStops) {
				return errors.Join(errs...)
			}
			rows, err := revokedRows(tctx, pool, grants, tenant, project)
			if err != nil {
				errs = append(errs, fmt.Errorf("fleet connections: project %d: %w", project, err))
				continue
			}
			for _, r := range rows {
				if r.BackendRef == "" {
					continue
				}
				if ctx.Err() != nil || (maxStops > 0 && stops >= maxStops) {
					return errors.Join(errs...)
				}
				stops++
				slog.InfoContext(tctx, "fleet connections: stop a server after the grant removal", "allocation_id", r.ID, "project_id", project)
				if err := withReleaseTimeout(tctx, func(ctx context.Context) error {
					return m.Deallocate(ctx, fleet.AllocationID(r.ID))
				}); err != nil {
					errs = append(errs, fmt.Errorf("fleet connections: stop allocation %d: %w", r.ID, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// revokedRows returns the rows to stop of one project: none while the grant
// is on. A grant read with no lock skips a granted project; a project that
// is not granted is read again under the project lock, so a start that
// commits after the list is refused, and a start that committed before is
// in the list.
func revokedRows(ctx context.Context, pool *db.Pool, grants fleet.TxGrantReader, tenant, project int64) ([]sqlcgen.ListConnectionAllocationsOfProjectRow, error) {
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
		rows, err = q.ListConnectionAllocationsOfProject(ctx, project)
		return err
	})
	return rows, err
}

// reconcileConnections makes the rows on each connection and the servers of
// the connection agree, as reconcileServers does for the platform default.
// A connection whose servers cannot be listed is skipped: its rows never end
// on a failed list.
func reconcileConnections(ctx context.Context, pool *db.Pool, m *fleet.Manager, tenants []int64, o FleetConnectionOptions) error {
	var (
		mu   sync.Mutex
		errs []error
	)
	run := newLimitedRun(o.ProbeConcurrency)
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
			if ctx.Err() != nil {
				break
			}
			run.do(func() {
				if err := reconcileConnection(tctx, pool, m, c, o.ProbeTimeout); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("fleet connections: connection %d: %w", c.ID, err))
					mu.Unlock()
				}
			})
		}
	}
	run.wait()
	return errors.Join(errs...)
}

func reconcileConnection(ctx context.Context, pool *db.Pool, m *fleet.Manager, c sqlcgen.ListConnectionsWithLiveAllocationsRow, listTimeout time.Duration) error {
	servers, err := listConnectionServers(ctx, m, c, listTimeout)
	if err != nil {
		slog.WarnContext(ctx, "fleet connections: the servers of a connection cannot be listed; its rows stay", "connection_id", c.ID, "error", err)
		return nil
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
		if rows, err = q.ListConnectionAllocationsToCheck(ctx, &c.ID); err != nil || len(labels) == 0 {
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
	for _, r := range rows {
		if running[r.BackendRef] && r.Status != fleet.StatusFailed.String() {
			continue
		}
		errs = append(errs, endGoneServer(ctx, m, checkRow{ID: r.ID, Status: r.Status, BackendRef: r.BackendRef}))
	}
	for _, s := range servers {
		if id, ok := ended[s.Label]; ok {
			slog.WarnContext(ctx, "fleet connections: stop a server whose allocation has ended", "allocation_id", id, "connection_id", c.ID)
			errs = append(errs, withReleaseTimeout(ctx, func(ctx context.Context) error {
				return m.StopRowServer(ctx, fleet.AllocationID(id), s.BackendRef)
			}))
		}
	}
	return errors.Join(errs...)
}

// listConnectionServers lists the servers of a connection with timeout. A
// plugin with no server list gives none: each row is then asked for its own
// state.
func listConnectionServers(ctx context.Context, m *fleet.Manager, c sqlcgen.ListConnectionsWithLiveAllocationsRow, timeout time.Duration) ([]fleet.RunningServer, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	servers, err := m.ConnectionServers(ctx, c.ProjectID, c.ID)
	if errors.Is(err, fleet.ErrUnsupported) {
		return nil, nil
	}
	return servers, err
}

// probeConnections tests the live connections whose health is older than
// five minutes or not known, oldest first in each tenant, of the projects
// with the grant, at most ProbesPerRun in one run.
func probeConnections(ctx context.Context, pool *db.Pool, tenants []int64, o FleetConnectionOptions) error {
	if o.Connections == nil || o.Grants == nil || o.ProbesPerRun <= 0 {
		return nil
	}
	var (
		mu   sync.Mutex
		errs []error
	)
	left := o.ProbesPerRun
	run := newLimitedRun(o.ProbeConcurrency)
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
			run.do(func() {
				if err := o.Connections.ProbeConnection(tctx, tenant, c.ProjectID, c.ID, o.ProbeTimeout); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("fleet connections: probe connection %d: %w", c.ID, err))
					mu.Unlock()
				}
			})
		}
	}
	run.wait()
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

// limitedRun runs functions with at most n at the same time; n <= 1 runs
// them one after another.
type limitedRun struct {
	sem chan struct{}
	wg  sync.WaitGroup
}

func newLimitedRun(n int) *limitedRun {
	return &limitedRun{sem: make(chan struct{}, max(n, 1))}
}

func (r *limitedRun) do(fn func()) {
	r.sem <- struct{}{}
	r.wg.Go(func() {
		defer func() { <-r.sem }()
		fn()
	})
}

func (r *limitedRun) wait() { r.wg.Wait() }
