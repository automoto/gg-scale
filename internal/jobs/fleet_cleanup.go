package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/riverqueue/river"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
)

// FleetCleanupKind is the River job kind that compares the game server rows
// with the servers of the fleet backend.
const FleetCleanupKind = "fleet_cleanup"

// FleetCleanupQueue is its own River queue, because a cluster that does not
// answer holds the worker for the whole run.
const FleetCleanupQueue = "fleet_cleanup"

// FleetCleanupArgs is the argument-less periodic job.
type FleetCleanupArgs struct{}

// Kind implements river.JobArgs.
func (FleetCleanupArgs) Kind() string { return FleetCleanupKind }

// InsertOpts makes a failed run final: the next one starts in minutes.
func (FleetCleanupArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 1, Queue: FleetCleanupQueue, UniqueOpts: oneOpenRun()}
}

// FleetCleanupWorker runs SweepFleet.
type FleetCleanupWorker struct {
	river.WorkerDefaults[FleetCleanupArgs]
	pool         *db.Pool
	fleet        *fleet.Manager
	unclaimedTTL time.Duration
	conns        FleetConnectionOptions
}

// NewFleetCleanupWorker returns a worker that does nothing when m is nil.
func NewFleetCleanupWorker(pool *db.Pool, m *fleet.Manager, unclaimedTTL time.Duration, conns FleetConnectionOptions) *FleetCleanupWorker {
	return &FleetCleanupWorker{pool: pool, fleet: m, unclaimedTTL: unclaimedTTL, conns: conns}
}

// Work implements river.Worker.
func (w *FleetCleanupWorker) Work(ctx context.Context, _ *river.Job[FleetCleanupArgs]) error {
	if w.fleet == nil {
		return nil
	}
	return SweepFleetWith(ctx, w.pool, w.fleet, w.unclaimedTTL, w.conns)
}

// SweepFleet is SweepFleetWith with no grant reader, no probe and no budget.
func SweepFleet(ctx context.Context, pool *db.Pool, m *fleet.Manager, unclaimedTTL time.Duration) error {
	return SweepFleetWith(ctx, pool, m, unclaimedTTL, FleetConnectionOptions{})
}

// SweepFleetWith stops the match servers that no player asked for in
// unclaimedTTL (0 keeps them for the life of the match), then makes the rows
// and the servers agree: a row whose server is gone ends, and a server whose
// row has ended stops. The work of the platform default runs first; the work
// of the project connections runs after it, inside the budget of conns.
func SweepFleetWith(ctx context.Context, pool *db.Pool, m *fleet.Manager, unclaimedTTL time.Duration, conns FleetConnectionOptions) error {
	expireErr := expireUnclaimedMatches(ctx, pool, unclaimedTTL)
	return errors.Join(expireErr,
		releaseUnclaimedMatches(ctx, pool, m),
		sweepMatchmakerResolutions(ctx, pool, m),
		reconcileServers(ctx, pool, m),
		sweepConnections(ctx, pool, m, conns))
}

func expireUnclaimedMatches(ctx context.Context, pool *db.Pool, ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}
	var tenants []int64
	if err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var err error
		tenants, err = sqlcgen.New(tx).ListTenantsWithUnclaimedFleetMatches(ctx, interval(ttl))
		return err
	}); err != nil {
		return fmt.Errorf("list unclaimed match servers: %w", err)
	}
	var errs []error
	for _, tenant := range tenants {
		tctx := db.WithTenant(ctx, tenant)
		if err := pool.Q(tctx, func(tx pgx.Tx) error {
			n, err := sqlcgen.New(tx).ExpireUnclaimedFleetMatches(tctx, interval(ttl))
			slog.InfoContext(tctx, "fleet cleanup: no player asked for these match servers", "tenant_id", tenant, "matches", n)
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("expire unclaimed matches of tenant %d: %w", tenant, err))
		}
	}
	return errors.Join(errs...)
}

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

// reconcileServers checks the rows of the platform default backend. Rows on a
// project connection are not checked here.
func reconcileServers(ctx context.Context, pool *db.Pool, m *fleet.Manager) error {
	backend := m.DefaultBackend()
	if backend == nil {
		return nil
	}
	var servers []fleet.RunningServer
	if lister, ok := backend.(fleet.ServerLister); ok {
		var err error
		servers, err = lister.ListServers(ctx, nil)
		if err != nil && !errors.Is(err, fleet.ErrUnsupported) {
			return fmt.Errorf("fleet cleanup: %w", err)
		}
		servers = fleet.AcceptedServers(servers)
	}
	tenants, err := shuffledTenantIDs(ctx, pool)
	if err != nil {
		return err
	}
	running := make(map[string]bool, len(servers))
	labels := make([]string, 0, len(servers))
	for _, s := range servers {
		running[s.BackendRef] = !s.Status.IsTerminal()
		labels = append(labels, s.Label)
	}
	var errs []error
	for _, tenant := range tenants {
		if ctx.Err() != nil {
			break // The next run continues.
		}
		tctx := db.WithTenant(ctx, tenant)
		if err := reconcileTenant(tctx, pool, m, backend, servers, running, labels); err != nil {
			errs = append(errs, fmt.Errorf("fleet cleanup: tenant %d: %w", tenant, err))
		}
	}
	return errors.Join(errs...)
}

func reconcileTenant(ctx context.Context, pool *db.Pool, m *fleet.Manager, backend fleet.Backend, servers []fleet.RunningServer, running map[string]bool, labels []string) error {
	var rows []sqlcgen.ListAllocationsToCheckRow
	ended := map[string]int64{}
	if err := pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		var err error
		if rows, err = q.ListAllocationsToCheck(ctx, sqlcgen.ListAllocationsToCheckParams{Backend: backend.Name(), StaleAge: interval(m.StaleRowAge())}); err != nil || len(labels) == 0 {
			return err
		}
		found, err := q.ListEndedAllocationLabels(ctx, sqlcgen.ListEndedAllocationLabelsParams{Backend: backend.Name(), Labels: labels})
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
			slog.WarnContext(ctx, "fleet cleanup: stop a server whose allocation has ended", "allocation_id", id, "backend_ref", s.BackendRef)
			errs = append(errs, withReleaseTimeout(ctx, func(ctx context.Context) error {
				return m.StopServer(ctx, fleet.AllocationID(id), s.BackendRef)
			}))
		}
	}
	return errors.Join(errs...)
}

// checkRow is a row that the reconcile checks.
type checkRow struct {
	ID         int64
	Status     string
	BackendRef string
}

// endGoneServer ends the row of a server that is gone, that never started, or
// that an earlier stop left on. A list can miss a server, so the backend of
// the row, on the connection of the row, is asked for this one first.
func endGoneServer(ctx context.Context, m *fleet.Manager, r checkRow) error {
	return withReleaseTimeout(ctx, func(ctx context.Context) error {
		id := fleet.AllocationID(r.ID)
		if r.Status != fleet.StatusPending.String() && r.Status != fleet.StatusFailed.String() {
			status, err := m.ServerStatus(ctx, id)
			if errors.Is(err, fleet.ErrUnsupported) {
				return nil
			}
			if err != nil && !errors.Is(err, fleet.ErrNotFound) {
				return fmt.Errorf("state of allocation %d: %w", r.ID, err)
			}
			if err == nil && !status.IsTerminal() {
				return nil
			}
		}
		// A start in progress is ended by a later run.
		if err := m.Deallocate(ctx, id); err != nil && !errors.Is(err, fleet.ErrStartInProgress) {
			return fmt.Errorf("end allocation %d: %w", r.ID, err)
		}
		return nil
	})
}

func withReleaseTimeout(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	return fn(ctx)
}

// deleteOldAllocations drops the ended game server rows, with their events.
func deleteOldAllocations(ctx context.Context, pool *db.Pool, retention time.Duration) error {
	if retention <= 0 {
		return nil
	}
	tenants, err := shuffledTenantIDs(ctx, pool)
	if err != nil {
		return err
	}
	var errs []error
	for _, tenant := range tenants {
		if ctx.Err() != nil {
			break // The next run continues.
		}
		tctx := db.WithTenant(ctx, tenant)
		if err := pool.Q(tctx, func(tx pgx.Tx) error {
			_, err := sqlcgen.New(tx).DeleteOldAllocations(tctx, interval(retention))
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("old allocations of tenant %d: %w", tenant, err))
		}
	}
	return errors.Join(errs...)
}
