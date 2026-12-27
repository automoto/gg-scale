package jobs

import (
	"context"
	"fmt"
	"math/rand/v2"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
)

// shuffledTenantIDs lists the tenants in a random order. A sweep can run out of
// time in a slow tenant, and with a fixed order the tenants after it would never
// get a turn.
func shuffledTenantIDs(ctx context.Context, pool *db.Pool) ([]int64, error) {
	var ids []int64
	if err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT id FROM tenants")
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	}); err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	rand.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] }) //nolint:gosec // G404: the order is no secret
	return ids, nil
}
