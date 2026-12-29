//go:build integration

package jobs_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/jobs"
)

func TestSweepSignInRecords(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := t.Context()
	exec := func(sql string) {
		t.Helper()
		_, err := raw.Exec(ctx, sql)
		require.NoError(t, err)
	}
	exec(`INSERT INTO tenants (id, name) VALUES (9401, 'a'), (9402, 'b')`)
	exec(`INSERT INTO projects (id, tenant_id, name) VALUES (9401, 9401, 'a'), (9402, 9402, 'b')`)
	exec(`INSERT INTO project_players (id, tenant_id, project_id, external_id) VALUES (9401, 9401, 9401, 'p1'), (9402, 9402, 9402, 'p2')`)
	exec(`INSERT INTO control_panel_users (id, email, password_hash) VALUES (9401, 'u@example.com', 'x')`)
	exec(`INSERT INTO player_accounts (email, password_hash) VALUES ('p@example.com', 'x')`)
	// More rows than one batch.
	exec(`INSERT INTO sessions (tenant_id, project_id, player_id, refresh_hash, expires_at)
		SELECT id, project_id, id, sha256((id || '-' || n)::bytea), now() - interval '3 days' FROM project_players, generate_series(1, 6000) n`)
	exec(`INSERT INTO sessions (tenant_id, project_id, player_id, refresh_hash, expires_at, revoked_at, revoked_reason) VALUES
		(9401, 9401, 9401, 'live', now() + interval '1 day', NULL, NULL),
		(9402, 9402, 9402, 'used token that can come back', now() + interval '1 day', now() - interval '20 days', 'rotated')`)
	exec(`INSERT INTO control_panel_sessions (control_panel_user_id, refresh_hash, csrf_secret, expires_at, ip) VALUES
		(9401, 'ended', 'x', now() - interval '3 days', '192.0.2.1'), (9401, 'live', 'x', now() + interval '1 day', '192.0.2.1')`)
	exec(`INSERT INTO player_account_sessions (player_account_id, refresh_hash, expires_at)
		SELECT a.id, k.name::bytea, now() + k.life::interval FROM player_accounts a, (VALUES ('ended', '-3 days'), ('live', '1 day')) k(name, life)`)
	exec(`INSERT INTO email_challenges (tenant_id, project_id, email, code_hash, salt, expires_at, last_sent_at, locked_until) VALUES
		(9401, 9401, 'ended@example.com',  'x', 'x', now() - interval '8 days', now() - interval '8 days', NULL),
		(9402, 9402, 'ended@example.com',  'x', 'x', now() - interval '8 days', now() - interval '8 days', now() - interval '7 days'),
		(9401, 9401, 'recent@example.com', 'x', 'x', now() - interval '1 day',  now() - interval '1 day',  NULL),
		(9401, 9401, 'locked@example.com', 'x', 'x', now() - interval '8 days', now() - interval '8 days', now() + interval '1 hour')`)
	exec(`INSERT INTO party_code_attempts (tenant_id, project_id, subject, failures, window_start, blocked_until) VALUES
		(9401, 9401, 'ended', 3, now() - interval '8 days', NULL),
		(9401, 9401, 'recent', 3, now(), NULL),
		(9402, 9402, 'blocked', 3, now() - interval '8 days', now() + interval '1 hour')`)
	exec(`INSERT INTO party_code_ip_attempts (ip, failures, window_start, blocked_until) VALUES
		('ended', 3, now() - interval '8 days', NULL), ('recent', 3, now(), NULL), ('blocked', 3, now() - interval '8 days', now() + interval '1 hour')`)

	require.NoError(t, jobs.SweepSignInRecords(ctx, appRolePool(t, raw)))

	for table, tc := range map[string]struct {
		key  string
		want []string
	}{
		"sessions":                {`convert_from(refresh_hash, 'UTF8')`, []string{"live", "used token that can come back"}},
		"control_panel_sessions":  {`convert_from(refresh_hash, 'UTF8')`, []string{"live"}},
		"player_account_sessions": {`convert_from(refresh_hash, 'UTF8')`, []string{"live"}},
		"email_challenges":        {`email::text`, []string{"locked@example.com", "recent@example.com"}},
		"party_code_attempts":     {`subject`, []string{"blocked", "recent"}},
		"party_code_ip_attempts":  {`ip`, []string{"blocked", "recent"}},
	} {
		t.Run(table, func(t *testing.T) {
			var n int
			require.NoError(t, raw.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n))
			require.Len(t, tc.want, n)
			rows, err := raw.Query(ctx, `SELECT `+tc.key+` FROM `+table+` ORDER BY 1`)
			require.NoError(t, err)
			got, err := pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
