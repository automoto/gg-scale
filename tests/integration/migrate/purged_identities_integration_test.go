//go:build integration

// e2e:bucket b

package migrate_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/migrate"
)

// A server of the previous release can purge a player during the update, and
// keeps no hash. So the migration keeps the hashes of the blocked players that
// wait for deletion.
func TestPurgedIdentities_should_keep_the_blocked_players_that_wait_for_deletion(t *testing.T) {
	dsn := startPostgres(t)
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Up())
	db := openDB(t, dsn)
	execMigrationFile(t, db, "0090_purged_player_identities.down.sql")
	_, err = db.Exec(`
		WITH t AS (INSERT INTO tenants (name) VALUES ('t') RETURNING id),
		p AS (INSERT INTO projects (tenant_id, name) SELECT id, 'p' FROM t RETURNING id, tenant_id),
		a AS (INSERT INTO player_accounts (email, email_verified_at) VALUES ('banned@example.test', now()) RETURNING id),
		b AS (INSERT INTO tenant_player_bans (tenant_id, player_account_id) SELECT t.id, a.id FROM t, a)
		INSERT INTO project_players (tenant_id, project_id, external_id, identity_kind, player_account_id, delete_requested_at, disabled_at)
		SELECT p.tenant_id, p.id, x.name, x.kind, CASE WHEN x.banned THEN a.id END, now() - x.asked, now() - x.disabled
		FROM p, a, (VALUES
			('banned',               'custom',    true,  interval '1 day', interval '1 day'),
			('disabled by an admin', 'custom',    false, interval '1 day', interval '2 days'),
			('leaves alone',         'custom',    false, interval '1 day', interval '1 day'),
			('banned and stays',     'custom',    true,  NULL,             NULL),
			('made-up ID',           'generated', true,  interval '1 day', interval '1 day')
		) AS x(name, kind, banned, asked, disabled)`)
	require.NoError(t, err)

	execMigrationFile(t, db, "0090_purged_player_identities.up.sql")

	rows, err := db.Query(`SELECT p.external_id, k.player_account_id IS NOT NULL
		FROM purged_player_identities k JOIN project_players p ON p.id = k.player_id
		WHERE k.identity_hash = purged_identity_hash(p.project_id, 'id', p.external_id) ORDER BY 1`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	got := map[string]bool{}
	for rows.Next() {
		var name string
		var account bool
		require.NoError(t, rows.Scan(&name, &account))
		got[name] = account
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]bool{"banned": true, "disabled by an admin": false}, got)
}
