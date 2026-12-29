package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/riverqueue/river"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
)

// MatchmakerGCKind is the River job kind for the matchmaker retention sweep.
const MatchmakerGCKind = "matchmaker_gc"

// matchmakerTicketRetention is how long terminal (matched/cancelled/failed)
// tickets are kept for polling and debugging before the sweep drops them.
const matchmakerTicketRetention = 24 * time.Hour

// releaseTimeout is the longest wait for the backend to release one server.
const releaseTimeout = 30 * time.Second

// MatchmakerGCArgs is the (argument-less) periodic GC job. River schedules it
// on the elected leader, so it runs once across the fleet rather than once
// per instance.
type MatchmakerGCArgs struct{}

// Kind implements river.JobArgs.
func (MatchmakerGCArgs) Kind() string { return MatchmakerGCKind }

// MatchmakerGCWorker deletes expired matchmaker_matches rows and terminal
// tickets past retention.
type MatchmakerGCWorker struct {
	river.WorkerDefaults[MatchmakerGCArgs]
	pool                *db.Pool
	releaser            MatchmakerAllocationReleaser
	allocationRetention time.Duration
}

// MatchmakerAllocationReleaser is the fleet manager surface used by GC.
type MatchmakerAllocationReleaser interface {
	Deallocate(ctx context.Context, id fleet.AllocationID) error
}

// NewMatchmakerGCWorker returns a worker bound to the app pool and fleet
// allocation releaser. A nil releaser preserves candidates for a later retry.
// Ended game server rows are deleted after allocationRetention; 0 keeps them.
func NewMatchmakerGCWorker(pool *db.Pool, releaser MatchmakerAllocationReleaser, allocationRetention time.Duration) *MatchmakerGCWorker {
	return &MatchmakerGCWorker{pool: pool, releaser: releaser, allocationRetention: allocationRetention}
}

// Work implements river.Worker by sweeping matchmaker retention.
func (w *MatchmakerGCWorker) Work(ctx context.Context, _ *river.Job[MatchmakerGCArgs]) error {
	oldErr := deleteOldAllocations(ctx, w.pool, w.allocationRetention)
	return errors.Join(oldErr, SweepMatchmakerRecords(ctx, w.pool, w.releaser))
}

// SweepMatchmakerRecords drops expired match rows and terminal tickets, then
// releases expired unclaimed fleet allocations. The rows come first and the
// two kinds of release run side by side, so a backend that does not answer
// delays only its own servers. Backend cleanup happens outside a database
// transaction; match deletion follows only on success so River retries
// preserve reconciliation state.
func SweepMatchmakerRecords(ctx context.Context, pool *db.Pool, releaser MatchmakerAllocationReleaser) error {
	deleteErr := deleteExpiredMatchmakerRows(ctx, pool)
	var resolutionErr, matchErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		defer recoverTo(&resolutionErr)
		resolutionErr = sweepMatchmakerResolutions(ctx, pool, releaser)
	})
	wg.Go(func() {
		defer recoverTo(&matchErr)
		matchErr = releaseUnclaimedMatches(ctx, pool, releaser)
	})
	wg.Wait()
	return errors.Join(deleteErr, resolutionErr, matchErr)
}

// recoverTo turns a panic into an error. River does this only in the goroutine
// of the job, so a panic in another one would stop the server.
func recoverTo(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("matchmaker GC: panic: %v\n%s", r, debug.Stack())
	}
}

func releaseUnclaimedMatches(ctx context.Context, pool *db.Pool, releaser MatchmakerAllocationReleaser) error {
	var candidates []sqlcgen.ListExpiredUnclaimedMatchmakerAllocationsRow
	if err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var err error
		candidates, err = sqlcgen.New(tx).ListExpiredUnclaimedMatchmakerAllocations(ctx)
		return err
	}); err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}
	if releaser == nil {
		return fmt.Errorf("matchmaker GC: no allocation releaser for %d expired match(es)", len(candidates))
	}
	var errs []error
	var released int64
	for _, c := range candidates {
		deleted, err := releaseUnclaimedMatch(db.WithTenant(ctx, c.TenantID), pool, releaser, c)
		if err != nil {
			errs = append(errs, err)
		}
		released += deleted
	}
	if released == 0 && len(errs) == 0 {
		return nil // Only matches whose row stays for its first hour.
	}
	slog.InfoContext(ctx, "matchmaker GC: unclaimed servers", "allocations_released", released, "allocations_kept", len(errs))
	return errors.Join(errs...)
}

// releaseUnclaimedMatch returns the number of deleted match rows. The release of
// a server that is already stopped does nothing.
func releaseUnclaimedMatch(ctx context.Context, pool *db.Pool, releaser MatchmakerAllocationReleaser, c sqlcgen.ListExpiredUnclaimedMatchmakerAllocationsRow) (int64, error) {
	if err := pool.Q(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).MarkMatchmakerReleaseAttempt(ctx, c.ID)
	}); err != nil {
		return 0, fmt.Errorf("mark release of match %s: %w", c.ID, err)
	}
	releaseCtx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	if err := releaser.Deallocate(releaseCtx, fleet.AllocationID(c.AllocationID)); err != nil {
		return 0, fmt.Errorf("deallocate match %s allocation %d: %w", c.ID, c.AllocationID, err)
	}
	var deleted int64
	if err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var err error
		deleted, err = sqlcgen.New(tx).DeleteExpiredUnclaimedMatchmakerMatch(ctx, c.ID)
		return err
	}); err != nil {
		return 0, fmt.Errorf("delete match %s after deallocation: %w", c.ID, err)
	}
	return deleted, nil
}

func deleteExpiredMatchmakerRows(ctx context.Context, pool *db.Pool) error {
	return pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		matches, err := q.DeleteExpiredMatchmakerMatches(ctx)
		if err != nil {
			return err
		}
		tickets, err := q.DeleteTerminalMatchmakerTickets(ctx, pgtype.Interval{
			Microseconds: matchmakerTicketRetention.Microseconds(),
			Valid:        true,
		})
		if err != nil {
			return err
		}
		retention := pgtype.Interval{Microseconds: matchmakerTicketRetention.Microseconds(), Valid: true}
		entries, err := q.DeleteTerminalMatchmakingEntries(ctx, retention)
		if err != nil {
			return err
		}
		parties, err := q.DeleteClosedParties(ctx, retention)
		if err != nil {
			return err
		}
		if matches > 0 || tickets > 0 || entries > 0 || parties > 0 {
			slog.InfoContext(ctx, "matchmaker GC",
				"matches_deleted", matches, "tickets_deleted", tickets,
				"entries_deleted", entries, "parties_deleted", parties)
		}
		return nil
	})
}
