package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// identityKindBackfillBatch bounds one backfill transaction.
const identityKindBackfillBatch = 500

// identityKindBackfillBudget bounds one run of the backfill inside the purge
// job (River ends a job after one minute by default).
const identityKindBackfillBudget = 30 * time.Second

// BackfillPlayerIdentityKinds stores project_players.identity_kind for the
// players that have none: rows from before migration 0067, and rows that the
// previous release writes during a rollout. Reads already use the same rule
// for such a row, so this changes no answer; it makes the stored value the
// lasting record. Each batch is one short transaction in the tenant's own
// RLS scope (the rule reads the audit log of the tenant). When ctx ends, the
// sweep stops between batches with no error: the next run continues.
func BackfillPlayerIdentityKinds(ctx context.Context, pool *db.Pool, batch int32) error {
	var tenantIDs []int64
	if err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT id FROM tenants ORDER BY id")
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		tenantIDs = ids
		return err
	}); err != nil {
		return fmt.Errorf("identity kind backfill: list tenants: %w", err)
	}

	var stored, failed int64
tenants:
	for _, tenantID := range tenantIDs {
		tctx := db.WithTenant(ctx, tenantID)
		for {
			if ctx.Err() != nil {
				slog.InfoContext(ctx, "identity kind backfill: time is up, the next run continues")
				break tenants
			}
			var n int64
			err := pool.Q(tctx, func(tx pgx.Tx) error {
				var qerr error
				n, qerr = sqlcgen.New(tx).BackfillPlayerIdentityKindBatch(tctx, batch)
				return qerr
			})
			if err != nil {
				slog.WarnContext(ctx, "identity kind backfill: tenant failed", "err", err, "tenant_id", tenantID)
				failed++
				break
			}
			stored += n
			if n < int64(batch) {
				break
			}
		}
	}
	if stored > 0 {
		slog.InfoContext(ctx, "identity kind backfill", "players_stored", stored)
	}
	if failed > 0 {
		return fmt.Errorf("identity kind backfill: %d tenant(s) failed", failed)
	}
	return nil
}
