package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/jackc/pgx/v5"
)

// orphanAllocation is a server that a match started and did not commit.
type orphanAllocation struct {
	tenant        int64
	Resolution    string
	Allocation    int64
	NextAttemptAt time.Time
}

// sweepMatchmakerResolutions releases the servers of matches that never
// committed. Finding the tenants is privileged; the rest stays tenant-scoped.
// Most resolution rows have no server, so one query for each tenant finds
// those that have one, and the number of the other rows does not matter.
func sweepMatchmakerResolutions(ctx context.Context, pool *db.Pool, releaser MatchmakerAllocationReleaser) error {
	var tenants []int64
	err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT tenant_id FROM matchmaking_resolutions WHERE expires_at<now()`)
		if err != nil {
			return err
		}
		tenants, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	if err != nil {
		return err
	}
	var errs []error
	var orphans []orphanAllocation
	for _, tenant := range tenants {
		found, err := tenantOrphans(db.WithTenant(ctx, tenant), pool, tenant)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolutions of tenant %d: %w", tenant, err))
			continue
		}
		orphans = append(orphans, found...)
	}
	// The longest wait since the last attempt first, across tenants.
	slices.SortStableFunc(orphans, func(a, b orphanAllocation) int { return a.NextAttemptAt.Compare(b.NextAttemptAt) })
	for _, o := range orphans {
		if err := releaseOrphan(db.WithTenant(ctx, o.tenant), pool, releaser, o); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// tenantOrphans deletes the old rows of the tenant that have no live server,
// and returns the live servers of the expired rows. A row stays for a day as a
// tombstone for delayed writes from an interrupted backend call.
func tenantOrphans(ctx context.Context, pool *db.Pool, tenant int64) ([]orphanAllocation, error) {
	var orphans []orphanAllocation
	err := pool.Q(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM matchmaking_resolutions r WHERE expires_at<now()-interval '24 hours' AND NOT EXISTS(SELECT 1 FROM game_server_allocations a WHERE a.project_id=r.project_id AND a.metadata->>'ggscale.dev/resolution-id'=r.id AND a.status IN ('pending','ready','allocated','failed'))`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT r.id AS resolution, a.id AS allocation, r.next_attempt_at
			FROM matchmaking_resolutions r
			JOIN game_server_allocations a ON a.project_id=r.project_id AND a.metadata->>'ggscale.dev/resolution-id'=r.id
			WHERE r.expires_at<now() AND r.next_attempt_at<=now() AND a.status IN ('pending','ready','allocated','failed')
			ORDER BY r.next_attempt_at, r.id, a.id LIMIT 100`)
		if err != nil {
			return err
		}
		orphans, err = pgx.CollectRows(rows, pgx.RowToStructByName[orphanAllocation])
		return err
	})
	for i := range orphans {
		orphans[i].tenant = tenant
	}
	return orphans, err
}

func releaseOrphan(ctx context.Context, pool *db.Pool, releaser MatchmakerAllocationReleaser, o orphanAllocation) error {
	if releaser == nil {
		return fmt.Errorf("resolution %s needs allocation cleanup", o.Resolution)
	}
	// Before the call to the backend, which can use all the time of the run.
	if err := pool.Q(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE matchmaking_resolutions SET next_attempt_at=now()+interval '5 minutes' WHERE id=$1`, o.Resolution)
		return err
	}); err != nil {
		return err
	}
	releaseCtx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	if err := releaser.Deallocate(releaseCtx, fleet.AllocationID(o.Allocation)); err != nil {
		return fmt.Errorf("deallocate allocation %d of resolution %s: %w", o.Allocation, o.Resolution, err)
	}
	return nil
}
