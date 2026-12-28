//go:build integration

package jobs_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/jobs"
)

// One tenant whose rows are locked uses all the time of each run. The tenants
// after it must still get a turn in some of the runs.
func TestSweeps_should_reach_a_tenant_when_the_one_before_it_is_slow(t *testing.T) {
	for name, c := range map[string]struct {
		seed, lock, done string
		run              func(context.Context, *db.Pool) error
	}{
		"game sessions": {
			seed: `INSERT INTO game_session (id, tenant_id, project_id, host_player_id, join_code, state, props, max_players, expires_at)
			       SELECT 'gs_' || id, tenant_id, project_id, id, 'CODE' || id, 'open', '{}', 2, now() - interval '1 hour' FROM project_players`,
			lock: `SELECT 1 FROM game_session WHERE tenant_id = 9301 FOR UPDATE`,
			done: `SELECT NOT EXISTS (SELECT 1 FROM game_session WHERE tenant_id = 9302)`,
			run:  jobs.SweepExpiredGameSessions,
		},
		"leaderboard periods": {
			seed: `INSERT INTO leaderboards (tenant_id, project_id, name, reset_schedule, period_started_at, next_reset_at)
			       SELECT tenant_id, id, 'cup', 'daily', now() - interval '2 days', now() - interval '1 day' FROM projects`,
			lock: `SELECT 1 FROM leaderboards WHERE tenant_id = 9301 FOR UPDATE`,
			done: `SELECT current_period = 1 FROM leaderboards WHERE tenant_id = 9302`,
			run: func(ctx context.Context, pool *db.Pool) error {
				return jobs.ResetDueLeaderboardPeriods(ctx, pool, time.Now())
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			pool, raw := startJobsDB(t)
			for _, sql := range []string{
				`INSERT INTO tenants (id, name) VALUES (9301, 'blocked'), (9302, 'waiting')`,
				`INSERT INTO projects (id, tenant_id, name) VALUES (9301, 9301, 'a'), (9302, 9302, 'b')`,
				`INSERT INTO project_players (id, tenant_id, project_id, external_id) VALUES (9301, 9301, 9301, 'p1'), (9302, 9302, 9302, 'p2')`,
				c.seed,
			} {
				_, err := raw.Exec(ctx, sql)
				require.NoError(t, err)
			}
			hold, err := raw.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = hold.Rollback(ctx) }()
			_, err = hold.Exec(ctx, c.lock)
			require.NoError(t, err)

			var done bool
			for range 20 { // The order of the tenants is random.
				run, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
				_ = c.run(run, pool)
				cancel()
				require.NoError(t, raw.QueryRow(ctx, c.done).Scan(&done))
				if done {
					break
				}
			}

			assert.True(t, done)
		})
	}
}

// The delete of a session looks up its signals by the session alone.
func TestSessionDelete_should_find_its_signals_with_an_index(t *testing.T) {
	_, raw := startJobsDB(t)

	var found bool
	require.NoError(t, raw.QueryRow(t.Context(), `
		SELECT EXISTS (
			SELECT 1 FROM pg_index i
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
			WHERE i.indrelid = 'game_session_signal'::regclass AND i.indisvalid AND a.attname = 'session_id')`).Scan(&found))

	assert.True(t, found)
}
