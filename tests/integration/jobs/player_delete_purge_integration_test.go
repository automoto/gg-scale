//go:build integration

package jobs_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/jobs"
)

// The purge sweep hard-deletes players whose delete request passed the grace
// window, cascading over their per-project data, while pending-within-grace
// and untouched players survive. Audit rows written by the purged player stay
// with a NULL actor, the sweep writes its own player.purge service audit rows,
// and tenants.player_count drops only for rows that held a quota slot.

const purgeGrace = 720 * time.Hour

func appRolePool(t *testing.T, raw *pgxpool.Pool) *db.Pool {
	t.Helper()
	appConfig := raw.Config().Copy()
	appConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	appPGX, err := pgxpool.NewWithConfig(context.Background(), appConfig)
	require.NoError(t, err)
	t.Cleanup(appPGX.Close)
	return db.NewPool(appPGX)
}

func TestSweepDuePlayerDeletes_purges_only_due_players(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()

	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) VALUES (8101, 'purge-a', 3), (8102, 'purge-b', 1);
INSERT INTO projects (id, tenant_id, name) VALUES (8101, 8101, 'p-a'), (8102, 8102, 'p-b');
INSERT INTO project_players (id, tenant_id, project_id, external_id, disabled_at, delete_requested_at, deleted_at)
VALUES
    (8111, 8101, 8101, 'due',        now() - interval '31 days', now() - interval '31 days', NULL),
    (8112, 8101, 8101, 'in-grace',   now() - interval '1 day',   now() - interval '1 day',   NULL),
    (8113, 8101, 8101, 'untouched',  NULL,                       NULL,                       NULL),
    (8114, 8101, 8101, 'due-soft',   now() - interval '31 days', now() - interval '31 days', now() - interval '40 days'),
    (8121, 8102, 8102, 'due-b',      now() - interval '31 days', now() - interval '31 days', NULL)`)
	require.NoError(t, err)

	_, err = raw.Exec(ctx, `
INSERT INTO sessions (tenant_id, project_id, player_id, refresh_hash, expires_at)
VALUES (8101, 8101, 8111, '\x01', now() + interval '1 day');
INSERT INTO presence (tenant_id, player_id) VALUES (8101, 8111);
INSERT INTO leaderboards (id, tenant_id, project_id, name) VALUES (8101, 8101, 8101, 'lb');
INSERT INTO leaderboard_entries (tenant_id, leaderboard_id, player_id, period, score)
VALUES (8101, 8101, 8111, 0, 42);
INSERT INTO storage_objects (tenant_id, project_id, owner_user_id, key, value)
VALUES (8101, 8101, 8111, 'save', '{}');
INSERT INTO matchmaking_tickets (tenant_id, project_id, player_id, mode)
VALUES (8101, 8101, 8111, 'match_only');
INSERT INTO game_invite (tenant_id, project_id, from_player_id, to_player_id, session_id, join_code, expires_at)
VALUES (8101, 8101, 8111, 8112, 'sess-1', 'JOIN01', now() + interval '1 day');
INSERT INTO game_session (id, join_code, tenant_id, project_id, host_player_id, expires_at)
VALUES ('sess-1', 'JOIN01', 8101, 8101, 8111, now() + interval '1 day'),
       ('sess-2', 'JOIN02', 8101, 8101, 8112, now() + interval '1 day');
INSERT INTO game_session_peer (tenant_id, session_id, player_id) VALUES (8101, 'sess-1', 8112);
INSERT INTO game_session_signal (tenant_id, session_id, from_player_id, to_player_id, negotiation_id, kind, payload)
VALUES (8101, 'sess-2', 8111, 8112, 'n1', 'offer', 'sdp-from-doomed'),
       (8101, 'sess-2', 8112, 8111, 'n1', 'answer', 'sdp-to-doomed'),
       (8101, 'sess-2', 8112, 8113, 'n2', 'offer', 'sdp-between-survivors');
INSERT INTO audit_log (tenant_id, actor_user_id, action) VALUES (8101, 8111, 'auth.delete_request')`)
	require.NoError(t, err)

	pool := appRolePool(t, raw)
	require.NoError(t, jobs.SweepDuePlayerDeletes(ctx, pool, purgeGrace, time.Now()))

	var survivors []int64
	rows, err := raw.Query(ctx, `SELECT id FROM project_players ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		survivors = append(survivors, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int64{8112, 8113}, survivors, "only in-grace and untouched players survive")

	for _, c := range []struct {
		name  string
		query string
	}{
		{"sessions", `SELECT count(*) FROM sessions WHERE player_id = 8111`},
		{"presence", `SELECT count(*) FROM presence WHERE player_id = 8111`},
		{"leaderboard_entries", `SELECT count(*) FROM leaderboard_entries WHERE player_id = 8111`},
		{"storage_objects", `SELECT count(*) FROM storage_objects WHERE owner_user_id = 8111`},
		{"matchmaking_tickets", `SELECT count(*) FROM matchmaking_tickets WHERE player_id = 8111`},
		{"game_invite", `SELECT count(*) FROM game_invite WHERE from_player_id = 8111`},
		{"hosted game_session", `SELECT count(*) FROM game_session WHERE host_player_id = 8111`},
		{"game_session_peer", `SELECT count(*) FROM game_session_peer WHERE session_id = 'sess-1'`},
		{"game_session_signal", `SELECT count(*) FROM game_session_signal WHERE from_player_id = 8111 OR to_player_id = 8111`},
	} {
		var n int64
		require.NoError(t, raw.QueryRow(ctx, c.query).Scan(&n))
		assert.Zero(t, n, "%s rows must cascade away", c.name)
	}

	// Signals between surviving players in the surviving session stay: the
	// purge removes only rows addressed to or sent by the deleted player.
	var survivorSignals int64
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT count(*) FROM game_session_signal WHERE session_id = 'sess-2'`).Scan(&survivorSignals))
	assert.Equal(t, int64(1), survivorSignals)

	var actor *int64
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT actor_user_id FROM audit_log WHERE tenant_id = 8101 AND action = 'auth.delete_request'`).
		Scan(&actor))
	assert.Nil(t, actor, "the purged player's audit rows survive with a NULL actor")

	var purgeAuditsA, purgeAuditsB int64
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT count(*) FROM audit_log
		 WHERE tenant_id = 8101 AND action = 'player.purge' AND actor_service = 'player_delete_purge'`).
		Scan(&purgeAuditsA))
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT count(*) FROM audit_log
		 WHERE tenant_id = 8102 AND action = 'player.purge' AND actor_service = 'player_delete_purge'`).
		Scan(&purgeAuditsB))
	assert.Equal(t, int64(2), purgeAuditsA, "one purge audit per deleted player in tenant a")
	assert.Equal(t, int64(1), purgeAuditsB, "one purge audit in tenant b")

	var countA, countB int64
	require.NoError(t, raw.QueryRow(ctx, `SELECT player_count FROM tenants WHERE id = 8101`).Scan(&countA))
	require.NoError(t, raw.QueryRow(ctx, `SELECT player_count FROM tenants WHERE id = 8102`).Scan(&countB))
	assert.Equal(t, int64(2), countA, "soft-deleted rows never held a slot; only the live purge decrements")
	assert.Equal(t, int64(0), countB)
}

// A per-project purge removes only that game's data. The player's global
// account, its friends and its links to other games are kept.
func TestSweepDuePlayerDeletes_keeps_linked_account(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()

	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) VALUES (8201, 'keep-acc', 2);
INSERT INTO projects (id, tenant_id, name) VALUES (8201, 8201, 'game-a'), (8202, 8201, 'game-b');
INSERT INTO player_accounts (id, email, password_hash, email_verified_at)
VALUES ('00000000-0000-0000-0000-000000008201', 'keep@example.test', '\x01', now()),
       ('00000000-0000-0000-0000-000000008202', 'pal@example.test', '\x01', now());
INSERT INTO project_players (id, tenant_id, project_id, external_id, player_account_id, disabled_at, delete_requested_at, delete_requested_by_admin)
VALUES (8211, 8201, 8201, 'due', '00000000-0000-0000-0000-000000008201', now() - interval '31 days', now() - interval '31 days', true),
       (8212, 8201, 8202, 'other-game', '00000000-0000-0000-0000-000000008201', NULL, NULL, false);
INSERT INTO friend_edges (from_account_id, to_account_id, status)
VALUES ('00000000-0000-0000-0000-000000008201', '00000000-0000-0000-0000-000000008202', 'accepted')`)
	require.NoError(t, err)

	require.NoError(t, jobs.SweepDuePlayerDeletes(ctx, appRolePool(t, raw), purgeGrace, time.Now()))

	var purged, account, friends, otherLink int64
	require.NoError(t, raw.QueryRow(ctx, `
SELECT (SELECT count(*) FROM project_players WHERE id = 8211),
       (SELECT count(*) FROM player_accounts WHERE id = '00000000-0000-0000-0000-000000008201'),
       (SELECT count(*) FROM friend_edges WHERE from_account_id = '00000000-0000-0000-0000-000000008201'),
       (SELECT count(*) FROM project_players WHERE id = 8212 AND player_account_id IS NOT NULL)`).
		Scan(&purged, &account, &friends, &otherLink))
	assert.Equal(t, []int64{0, 1, 1, 1}, []int64{purged, account, friends, otherLink},
		"game row purged; account, friend edge and other-game link kept")
}

func TestSweepDuePlayerDeletes_drains_batches_larger_than_batch_size(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()

	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) VALUES (8201, 'purge-batch', 150);
INSERT INTO projects (id, tenant_id, name) VALUES (8201, 8201, 'p-batch');
INSERT INTO project_players (id, tenant_id, project_id, external_id, disabled_at, delete_requested_at)
SELECT 8300 + n, 8201, 8201, 'bulk_' || n, now() - interval '31 days', now() - interval '31 days'
FROM generate_series(1, 150) n`)
	require.NoError(t, err)

	pool := appRolePool(t, raw)
	require.NoError(t, jobs.SweepDuePlayerDeletes(ctx, pool, purgeGrace, time.Now()))

	var left, count int64
	require.NoError(t, raw.QueryRow(ctx, `SELECT count(*) FROM project_players WHERE tenant_id = 8201`).Scan(&left))
	require.NoError(t, raw.QueryRow(ctx, `SELECT player_count FROM tenants WHERE id = 8201`).Scan(&count))
	assert.Zero(t, left, "every due player drains across batches")
	assert.Zero(t, count)
}

func TestSweepDuePlayerDeletes_should_lower_tenant_storage_usage(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) VALUES (8201, 'purge-storage', 2);
INSERT INTO projects (id, tenant_id, name) VALUES (8201, 8201, 'p');
INSERT INTO project_players (id, tenant_id, project_id, external_id, disabled_at, delete_requested_at)
VALUES (8211, 8201, 8201, 'due',  now() - interval '31 days', now() - interval '31 days'),
       (8212, 8201, 8201, 'keep', NULL, NULL);
INSERT INTO storage_objects (tenant_id, project_id, owner_user_id, key, value, deleted_at)
VALUES (8201, 8201, 8211, 'live',    '{"a":"due-player-live"}', NULL),
       (8201, 8201, 8211, 'deleted', '{"a":"due-player-soft-deleted"}', now() - interval '1 day'),
       (8201, 8201, 8212, 'live',    '{"a":"kept"}', NULL);
INSERT INTO tenant_storage_usage (tenant_id, total_bytes)
SELECT 8201, sum(octet_length(value::text)) FROM storage_objects
WHERE tenant_id = 8201 AND deleted_at IS NULL`)
	require.NoError(t, err)
	var keptBytes int64
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT octet_length(value::text) FROM storage_objects WHERE owner_user_id = 8212`).Scan(&keptBytes))

	require.NoError(t, jobs.SweepDuePlayerDeletes(ctx, appRolePool(t, raw), purgeGrace, time.Now()))

	var totalBytes int64
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT total_bytes FROM tenant_storage_usage WHERE tenant_id = 8201`).Scan(&totalBytes))
	assert.Equal(t, keptBytes, totalBytes)
}

// The purge holds the tenant lock. A sign-up locks a player row first and the
// tenant last, so a purge that waits for that player would deadlock with it.
func TestSweepDuePlayerDeletes_should_leave_a_locked_player_for_the_next_sweep(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) VALUES (8201, 'purge-locked', 2);
INSERT INTO projects (id, tenant_id, name) VALUES (8201, 8201, 'p');
INSERT INTO project_players (id, tenant_id, project_id, external_id, disabled_at, delete_requested_at)
VALUES (8211, 8201, 8201, 'locked', now() - interval '31 days', now() - interval '31 days'),
       (8212, 8201, 8201, 'free',   now() - interval '31 days', now() - interval '31 days')`)
	require.NoError(t, err)
	signup, err := raw.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = signup.Rollback(ctx) }()
	_, err = signup.Exec(ctx, `UPDATE project_players SET email = NULL WHERE id = 8211`)
	require.NoError(t, err)

	sweepCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, jobs.SweepDuePlayerDeletes(sweepCtx, appRolePool(t, raw), purgeGrace, time.Now()))

	var left []int64
	require.NoError(t, raw.QueryRow(ctx, `SELECT array_agg(id) FROM project_players WHERE tenant_id = 8201`).Scan(&left))
	assert.Equal(t, []int64{8211}, left)
}

// A purge deletes the rows of the player in each of these tables. Without an
// index it reads the rows of all tenants, with the tenant row locked. Postgres
// can use an index with a condition only when the condition is that the column
// is not null.
func TestPlayerPurge_should_find_the_rows_of_a_player_with_an_index(t *testing.T) {
	// These tables stay small: their rows end with a session or a party.
	small := []string{"game_invite", "game_session", "game_session_peer", "parties", "party_members"}
	_, raw := startJobsDB(t)

	rows, err := raw.Query(context.Background(), `
SELECT DISTINCT c.conrelid::regclass::text
FROM pg_constraint c
JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = c.conkey[cardinality(c.conkey)]
WHERE c.contype = 'f' AND c.confrelid = 'project_players'::regclass
  AND NOT EXISTS (
      SELECT 1 FROM pg_index i
      WHERE i.indrelid = c.conrelid AND i.indisvalid AND i.indkey[0] = a.attnum
        AND (i.indpred IS NULL OR pg_get_expr(i.indpred, i.indrelid) = '(' || a.attname || ' IS NOT NULL)'))
ORDER BY 1`)
	require.NoError(t, err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)

	assert.Equal(t, small, tables)
}

func TestSweepDuePlayerDeletes_a_slow_tenant_should_not_stop_the_others(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) SELECT n, 't' || n, 1 FROM generate_series(1, 4) n;
INSERT INTO projects (id, tenant_id, name) SELECT n, n, 'p' FROM generate_series(1, 4) n;
INSERT INTO project_players (tenant_id, project_id, external_id, identity_kind, disabled_at, delete_requested_at)
SELECT n, n, 'due', 'custom', now() - interval '31 days', now() - interval '31 days' FROM generate_series(1, 4) n`)
	require.NoError(t, err)
	slow, err := raw.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = slow.Rollback(ctx) }()
	_, err = slow.Exec(ctx, `SELECT 1 FROM tenants WHERE id = 1 FOR UPDATE`)
	require.NoError(t, err)

	sweepCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	assert.Error(t, jobs.SweepDuePlayerDeletes(sweepCtx, appRolePool(t, raw), purgeGrace, time.Now()))

	var left []int64
	require.NoError(t, raw.QueryRow(ctx, `SELECT array_agg(tenant_id) FROM project_players`).Scan(&left))
	assert.Equal(t, []int64{1}, left)
}

// A batch that needs more than its part of the time rolls back. It must not
// start again from the same point in each run.
func TestSweepDuePlayerDeletes_should_finish_a_batch_that_needs_most_of_the_time(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) VALUES (1, 'a', 2);
INSERT INTO projects (id, tenant_id, name) VALUES (1, 1, 'p');
INSERT INTO project_players (tenant_id, project_id, external_id, identity_kind, disabled_at, delete_requested_at)
SELECT 1, 1, 'due' || n, 'custom', now() - interval '31 days', now() - interval '31 days' FROM generate_series(1, 2) n;
CREATE FUNCTION slow_delete() RETURNS trigger AS $$ BEGIN PERFORM pg_sleep(1); RETURN OLD; END; $$ LANGUAGE plpgsql;
CREATE TRIGGER slow_delete BEFORE DELETE ON project_players FOR EACH ROW EXECUTE FUNCTION slow_delete()`)
	require.NoError(t, err)

	sweepCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	assert.NoError(t, jobs.SweepDuePlayerDeletes(sweepCtx, appRolePool(t, raw), purgeGrace, time.Now()))

	var left int64
	require.NoError(t, raw.QueryRow(ctx, `SELECT count(*) FROM project_players`).Scan(&left))
	assert.Zero(t, left)
}

func TestPlayerDeletePurgeWorker_slow_tenants_should_leave_time_for_the_backfill(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) SELECT n, 't' || n, 1 FROM generate_series(1, 6) n;
INSERT INTO projects (id, tenant_id, name) SELECT n, n, 'p' FROM generate_series(1, 6) n;
INSERT INTO project_players (tenant_id, project_id, external_id) SELECT n, n, 'old' FROM generate_series(1, 6) n`)
	require.NoError(t, err)
	slow, err := raw.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = slow.Rollback(ctx) }()
	_, err = slow.Exec(ctx, `SELECT 1 FROM tenants WHERE id < 6 FOR UPDATE`)
	require.NoError(t, err)

	jobCtx, cancel := context.WithTimeout(ctx, 13*time.Second)
	defer cancel()
	_ = jobs.NewPlayerDeletePurgeWorker(appRolePool(t, raw), purgeGrace).Work(jobCtx, nil)

	var left int64
	require.NoError(t, raw.QueryRow(ctx, `SELECT count(*) FROM project_players WHERE identity_kind IS NULL`).Scan(&left))
	assert.Zero(t, left)
	assert.NoError(t, jobCtx.Err())
}

// The external ID and the address of an invite can both be an email address.
func TestSweepDuePlayerDeletes_should_leave_no_address_of_the_player(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) VALUES (1, 'a', 1);
INSERT INTO projects (id, tenant_id, name) VALUES (1, 1, 'pa'), (2, 1, 'pb');
INSERT INTO control_panel_users (id, email, password_hash, email_verified_at) VALUES (1, 'admin@example.test', '\x01', now());
INSERT INTO project_players (id, tenant_id, project_id, external_id, identity_kind, email, email_verified_at, disabled_at, delete_requested_at)
VALUES (11, 1, 1, 'player@example.test', 'custom', 'player@example.test', now(), now() - interval '31 days', now() - interval '31 days');
INSERT INTO player_invitations (tenant_id, project_id, email, code_hash, expires_at, invited_by_user_id, accepted_at)
VALUES (1, 1, 'player@example.test', '\x01', now() - interval '40 days', 1, now() - interval '45 days'),
       (1, 1, 'other@example.test', '\x02', now() + interval '1 day', 1, NULL),
       (1, 2, 'player@example.test', '\x03', now() + interval '1 day', 1, NULL);`)
	require.NoError(t, err)

	require.NoError(t, jobs.SweepDuePlayerDeletes(ctx, appRolePool(t, raw), 30*24*time.Hour, time.Now()))

	var players, audits, invites int
	require.NoError(t, raw.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM project_players),
		(SELECT count(*) FROM audit_log WHERE payload::text LIKE '%player@example.test%'),
		(SELECT count(*) FROM player_invitations)`).Scan(&players, &audits, &invites))
	assert.Equal(t, []int{0, 0, 2}, []int{players, audits, invites}, "the invites of others and of other projects stay")
}

// A custom-token player can have the address only in the external ID, in the
// upper and lower case that the game uses.
func TestSweepDuePlayerDeletes_should_remove_the_invites_to_an_address_in_the_external_id(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name, player_count) VALUES (1, 'a', 1);
INSERT INTO projects (id, tenant_id, name) VALUES (1, 1, 'pa'), (2, 1, 'pb');
INSERT INTO control_panel_users (id, email, password_hash, email_verified_at) VALUES (1, 'admin@example.test', '\x01', now());
INSERT INTO project_players (id, tenant_id, project_id, external_id, identity_kind, disabled_at, delete_requested_at)
VALUES (11, 1, 1, 'Player@Example.test', 'custom', now() - interval '31 days', now() - interval '31 days');
INSERT INTO player_invitations (tenant_id, project_id, email, code_hash, expires_at, invited_by_user_id, accepted_at)
VALUES (1, 1, 'Player@Example.test', '\x01', now() - interval '40 days', 1, now() - interval '45 days'),
       (1, 1, 'player@example.test', '\x02', now() + interval '1 day', 1, NULL),
       (1, 1, 'other@example.test', '\x03', now() + interval '1 day', 1, NULL),
       (1, 2, 'player@example.test', '\x04', now() + interval '1 day', 1, NULL);`)
	require.NoError(t, err)

	require.NoError(t, jobs.SweepDuePlayerDeletes(ctx, appRolePool(t, raw), 30*24*time.Hour, time.Now()))

	rows, err := raw.Query(ctx, `SELECT project_id || ' ' || email FROM player_invitations ORDER BY 1`)
	require.NoError(t, err)
	left, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Equal(t, []string{"1 other@example.test", "2 player@example.test"}, left)
}
