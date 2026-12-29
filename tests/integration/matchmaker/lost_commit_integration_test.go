//go:build integration

// e2e:bucket b

package matchmaker_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/matchmaker"
)

// faultyCommitQueue returns an error for each commit. With after, the commit
// is in the database, as when the answer of the database is lost.
type faultyCommitQueue struct {
	*matchmaker.PGQueue
	after bool
}

func (q faultyCommitQueue) CommitMatch(ctx context.Context, claim *matchmaker.Claim, ids []int64, m *matchmaker.Match) (int64, error) {
	if q.after {
		if _, err := q.PGQueue.CommitMatch(ctx, claim, ids, m); err != nil {
			return 0, err
		}
	}
	return 0, errors.New("no answer from the database")
}

func TestWorker_commit_with_an_error(t *testing.T) {
	for name, tc := range map[string]struct {
		committed bool
		stopped   int64
		status    matchmaker.Status
	}{
		"should keep the server of a match that is committed": {true, 0, matchmaker.StatusMatched},
		"should stop the server when nothing is committed":    {false, 1, matchmaker.StatusQueued},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCleanupWorld(t)
			cfg := w.pool.Config().Copy()
			cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
				_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
				return err
			}
			app, err := pgxpool.NewWithConfig(t.Context(), cfg)
			require.NoError(t, err)
			t.Cleanup(app.Close)
			player, fleetID := w.player(t, "p"), w.fleet(t)
			ticket := w.enqueue(t, player, 0, matchmaker.EnqueueRequest{Mode: matchmaker.ModeFleetAllocation, FleetID: fleetID, MinCount: 1, MaxCount: 1})
			alloc := &allocatorRecorder{pool: w.pool, address: "10.0.0.1:7777"}
			queue := faultyCommitQueue{PGQueue: matchmaker.NewPGQueue(db.NewPool(app)), after: tc.committed}

			_ = matchmaker.NewWorker(queue, alloc, nil, matchmaker.WorkerConfig{MaxAttempts: 3}).Tick(t.Context())

			got, err := w.queue.Get(w.ctx, ticket, player)
			require.NoError(t, err)
			assert.Equal(t, tc.status, got.Status)
			assert.Equal(t, tc.stopped, alloc.deallocated.Load())
		})
	}
}
