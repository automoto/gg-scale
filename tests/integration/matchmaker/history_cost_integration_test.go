//go:build integration

// e2e:bucket b

package matchmaker_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/matchmaker"
)

// The old tickets stay for the retention time. A player who leaves, and a match,
// must not read them all: at many players this fills the database processor.
func TestPGQueue_should_not_read_the_old_tickets(t *testing.T) {
	const old = 6000
	tests := map[string]func(t *testing.T, w *cleanupWorld, q *matchmaker.PGQueue, a, b int64){
		"when a player leaves": func(t *testing.T, w *cleanupWorld, q *matchmaker.PGQueue, a, _ int64) {
			var player int64
			require.NoError(t, w.pool.QueryRow(w.ctx, `SELECT player_id FROM matchmaking_tickets WHERE id = $1`, a).Scan(&player))
			require.NoError(t, q.Cancel(w.ctx, a, player))
		},
		"when players match": func(t *testing.T, w *cleanupWorld, q *matchmaker.PGQueue, a, b int64) {
			claim, err := q.ClaimBucket(context.Background(), matchOnlyBucket(w.tenant, w.project, "duel"), 2, time.Minute, a, b)
			require.NoError(t, err)
			require.NotNil(t, claim)
			_, err = q.CommitTickets(context.Background(), claim, []int64{a, b}, "m1", "", "")
			require.NoError(t, err)
		},
	}
	for name, act := range tests {
		t.Run(name, func(t *testing.T) {
			w := newCleanupWorld(t)
			// The statistics of the tables are from before the players left, as in
			// a busy hour.
			w.junkBuckets(t, old/2)
			_, err := w.pool.Exec(w.ctx, `UPDATE matchmaking_tickets SET status = 'cancelled'`)
			require.NoError(t, err)
			_, err = w.pool.Exec(w.ctx, `UPDATE matchmaking_entries SET status = 'cancelled'`)
			require.NoError(t, err)
			a := w.enqueue(t, w.player(t, "a"), 0, duo("duel"))
			b := w.enqueue(t, w.player(t, "b"), 0, duo("duel"))
			w.pool.Reset() // A connection reports its counts when it closes.
			reads := func() (n int) {
				return w.count(t, `SELECT sum(seq_tup_read + idx_tup_fetch) FROM pg_stat_user_tables WHERE relname IN ('matchmaking_tickets', 'matchmaking_entries')`)
			}
			updates := func() int {
				return w.count(t, `SELECT n_tup_upd FROM pg_stat_user_tables WHERE relname = 'matchmaking_tickets'`)
			}
			time.Sleep(200 * time.Millisecond)
			readsBefore, updatesBefore := reads(), updates()
			own, err := pgxpool.New(context.Background(), w.pool.Config().ConnString())
			require.NoError(t, err)

			act(t, w, matchmaker.NewPGQueue(db.NewPool(own)), a, b)

			own.Close()
			require.Eventually(t, func() bool { return updates() > updatesBefore }, 5*time.Second, 50*time.Millisecond)
			assert.Less(t, reads()-readsBefore, old)
		})
	}
}
