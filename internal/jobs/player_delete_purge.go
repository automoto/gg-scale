package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/riverqueue/river"

	"github.com/automoto/gg-scale/internal/auditlog"
	"github.com/automoto/gg-scale/internal/cacheinvalidation"
	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// PlayerDeletePurgeKind is the River job kind for the player-deletion purge
// sweep.
const PlayerDeletePurgeKind = "player_delete_purge"

// playerDeletePurgeBatch bounds one delete transaction; a tenant with more
// due rows drains across several batches within the same sweep. It is small
// because the saves and sign-ups of the tenant wait for each batch.
const playerDeletePurgeBatch = 10

// playerDeletePurgeReserve is the end of the job time that the sweep leaves
// for the backfill.
const playerDeletePurgeReserve = 10 * time.Second

// PlayerDeletePurgeArgs is the (argument-less) periodic purge job. River
// schedules it on the elected leader, so it runs once across the fleet.
type PlayerDeletePurgeArgs struct{}

// Kind implements river.JobArgs.
func (PlayerDeletePurgeArgs) Kind() string { return PlayerDeletePurgeKind }

// PlayerDeletePurgeWorker hard-deletes players whose delete request has
// passed the grace window.
type PlayerDeletePurgeWorker struct {
	river.WorkerDefaults[PlayerDeletePurgeArgs]
	pool  *db.Pool
	grace time.Duration
}

// NewPlayerDeletePurgeWorker returns a worker bound to the app pool and the
// configured grace period.
func NewPlayerDeletePurgeWorker(pool *db.Pool, grace time.Duration) *PlayerDeletePurgeWorker {
	return &PlayerDeletePurgeWorker{pool: pool, grace: grace}
}

// Work implements river.Worker. The identity_kind backfill runs in this job
// and not in one of its own: a new job kind needs its worker one release
// before its first insert, and this sweep is the same per-tenant batch loop
// over project_players.
func (w *PlayerDeletePurgeWorker) Work(ctx context.Context, _ *river.Job[PlayerDeletePurgeArgs]) error {
	sctx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var stop context.CancelFunc
		sctx, stop = context.WithDeadline(ctx, deadline.Add(-playerDeletePurgeReserve))
		defer stop()
	}
	purgeErr := SweepDuePlayerDeletes(sctx, w.pool, w.grace, time.Now())
	// A part of the job's time only: the backfill continues in the next run.
	bctx, cancel := context.WithTimeout(ctx, identityKindBackfillBudget)
	defer cancel()
	return errors.Join(purgeErr, BackfillPlayerIdentityKinds(bctx, w.pool, identityKindBackfillBatch))
}

// SweepDuePlayerDeletes hard-deletes every player whose delete_requested_at
// lies at least one grace period in the past. FK cascades take the player's
// per-project data with the row; audit_log rows survive with a NULL actor.
// Each batch also writes one player.purge service audit row per player and
// releases the quota slots the deleted rows held (soft-deleted rows never
// held one).
//
// Tenants are listed via BootstrapQ (top-level scope, no RLS context); the
// deletes run inside each tenant's own RLS-scoped transaction because
// project_players FORCEs row level security and the app role has no
// BYPASSRLS. The FOR UPDATE in ListPlayersDueForPurge serializes against a
// racing cancel: the cancel lands first or reports "no pending deletion".
func SweepDuePlayerDeletes(ctx context.Context, pool *db.Pool, grace time.Duration, now time.Time) error {
	var tenantIDs []int64
	if err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT id FROM tenants ORDER BY id")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			tenantIDs = append(tenantIDs, id)
		}
		return rows.Err()
	}); err != nil {
		return fmt.Errorf("list tenants: %w", err)
	}

	cutoff := pgtype.Timestamptz{Time: now.Add(-grace), Valid: true}
	var purged, failed int64
	var slow []int64
	count := func(tenantID, n int64, err error) {
		purged += n
		if err != nil {
			slog.WarnContext(ctx, "player delete purge: tenant failed", "err", err, "tenant_id", tenantID)
			failed++
		}
	}
	// A random order and a part of the time for each tenant: one slow tenant
	// must not use the whole run each time.
	rand.Shuffle(len(tenantIDs), func(i, j int) { tenantIDs[i], tenantIDs[j] = tenantIDs[j], tenantIDs[i] }) //nolint:gosec // G404: the order is no secret
	for _, tenantID := range tenantIDs {
		if ctx.Err() != nil {
			break // The next run continues.
		}
		n, err := purgeWithTimeShare(db.WithTenant(ctx, tenantID), pool, cutoff, playerDeletePurgeBatch, 0.25)
		if errors.Is(err, context.DeadlineExceeded) {
			slow = append(slow, tenantID)
			err = nil
		}
		count(tenantID, n, err)
	}
	// A batch that needs more time than its part rolls back. With one player in
	// each transaction, the next run starts after the last deleted player.
	for _, tenantID := range slow {
		n, err := purgeWithTimeShare(db.WithTenant(ctx, tenantID), pool, cutoff, 1, 0.75)
		count(tenantID, n, err)
	}
	if purged > 0 {
		slog.InfoContext(ctx, "player delete purge", "players_purged", purged)
	}
	if failed > 0 {
		return fmt.Errorf("player delete purge: %d tenant(s) failed", failed)
	}
	return nil
}

// purgeWithTimeShare gives one tenant at most this share of the time that is
// left. The next run continues with the players that are still due.
func purgeWithTimeShare(ctx context.Context, pool *db.Pool, cutoff pgtype.Timestamptz, batchSize int32, share float64) (int64, error) {
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(float64(time.Until(deadline))*share))
		defer cancel()
	}
	return purgeDuePlayersForTenant(ctx, pool, cutoff, batchSize)
}

func purgeDuePlayersForTenant(ctx context.Context, pool *db.Pool, cutoff pgtype.Timestamptz, batchSize int32) (int64, error) {
	var purged int64
	for {
		var batch int64
		err := pool.Q(ctx, func(tx pgx.Tx) error {
			var qerr error
			batch, qerr = purgeOneBatch(ctx, tx, cutoff, batchSize)
			return qerr
		})
		if err != nil {
			return purged, err
		}
		purged += batch
		if batch < int64(batchSize) {
			return purged, nil
		}
	}
}

func purgeOneBatch(ctx context.Context, tx pgx.Tx, cutoff pgtype.Timestamptz, batchSize int32) (int64, error) {
	q := sqlcgen.New(tx)
	// Before the player rows, or the purge and a save would deadlock.
	if err := q.LockTenantForCounters(ctx); err != nil {
		return 0, fmt.Errorf("tenant counter lock: %w", err)
	}
	due, err := q.ListPlayersDueForPurge(ctx, sqlcgen.ListPlayersDueForPurgeParams{
		Cutoff: cutoff,
		Batch:  batchSize,
	})
	if err != nil || len(due) == 0 {
		return 0, err
	}

	ids := make([]int64, 0, len(due))
	var slotsHeld int64
	for _, p := range due {
		ids = append(ids, p.ID)
		if !p.DeletedAt.Valid {
			slotsHeld++
		}
		// No external ID: a game can use an email address for it, and this
		// row stays after the player.
		payload := map[string]any{
			"project_id":          p.ProjectID,
			"delete_requested_at": p.DeleteRequestedAt.Time,
		}
		if err := auditlog.WriteService(ctx, tx, "player_delete_purge", "player.purge",
			fmt.Sprintf("%d", p.ID), payload); err != nil {
			return 0, err
		}
	}
	// Signals carry no player FKs and survive the row cascade when the
	// session's host is someone else — remove them explicitly.
	if err := q.DeletePlayerGameSessionSignals(ctx, ids); err != nil {
		return 0, err
	}
	if err := q.DeleteInvitationsOfPlayers(ctx, ids); err != nil {
		return 0, err
	}
	// The cascade removes the players' storage objects, so take their live
	// bytes off the tenant storage counter in the same transaction.
	freed, err := q.SumLiveStorageBytesForPlayers(ctx, ids)
	if err != nil {
		return 0, err
	}
	if _, err := q.HardDeletePlayers(ctx, ids); err != nil {
		return 0, err
	}
	if err := cacheinvalidation.NotifySessionEpochs(ctx, tx, ids...); err != nil {
		return 0, err
	}
	if freed > 0 {
		if err := q.ApplyTenantStorageDelta(ctx, -freed); err != nil {
			return 0, err
		}
	}
	if slotsHeld > 0 {
		if err := q.ReleaseTenantPlayerSlots(ctx, slotsHeld); err != nil {
			return 0, err
		}
	}
	return int64(len(due)), nil
}
