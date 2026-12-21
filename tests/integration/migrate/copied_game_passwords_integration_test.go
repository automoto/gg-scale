//go:build integration

// e2e:bucket b

package migrate_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/migrate"
)

// Migration 0070 clears the password of a player account that still has the
// copy of the password hash of a game player with the same address, and ends
// its sessions on the player website. Any other password stays.
func TestCopiedGamePasswords_should_clear_only_the_copy_of_the_hash_of_a_game_player(t *testing.T) {
	// Arrange: the newest schema, and accounts in the shape that the previous
	// release left.
	dsn := startPostgres(t)
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Up())
	db := openDB(t, dsn)

	var tenantID, projectID int64
	require.NoError(t, db.QueryRow(`INSERT INTO tenants (name) VALUES ('copies') RETURNING id`).Scan(&tenantID))
	require.NoError(t, db.QueryRow(`INSERT INTO projects (tenant_id, name) VALUES ($1, 'p') RETURNING id`, tenantID).Scan(&projectID))
	cases := []struct {
		email       string
		accountHash string
		playerHash  string // "" when no game player has the address
		cleared     bool
	}{
		{"copied@example.test", "hash-a", "hash-a", true},
		{"Copied-Case@example.test", "hash-b", "hash-b", true},
		{"own@example.test", "hash-c", "hash-d", false},
		{"website-only@example.test", "hash-e", "", false},
	}
	for _, tc := range cases {
		_, err := db.Exec(`INSERT INTO player_accounts (email, password_hash, email_verified_at) VALUES ($1, $2, now())`,
			tc.email, []byte(tc.accountHash))
		require.NoError(t, err)
		if tc.playerHash == "" {
			continue
		}
		_, err = db.Exec(`INSERT INTO project_players (tenant_id, project_id, external_id, email, password_hash, email_verified_at)
			VALUES ($1, $2, $3, lower($3), $4, now())`, tenantID, projectID, tc.email, []byte(tc.playerHash))
		require.NoError(t, err)
	}

	// Act
	execMigrationFile(t, db, "0070_clear_copied_game_passwords.up.sql")

	// Assert: cleared means no password and one epoch bump.
	want := make([]bool, len(cases))
	got := make([]bool, len(cases))
	for i, tc := range cases {
		want[i] = tc.cleared
		require.NoError(t, db.QueryRow(
			`SELECT password_hash IS NULL AND session_epoch = 1 FROM player_accounts WHERE email = $1`,
			tc.email).Scan(&got[i]))
	}
	assert.Equal(t, want, got)
}
