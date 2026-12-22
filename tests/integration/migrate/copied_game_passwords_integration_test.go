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
// copy of the password hash of a game player, also when that player changed
// its email after the copy, and ends its sessions on the player website. Any
// other password stays.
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
		playerEmail string // the email of the game player now; "" when there is no game player
		playerHash  string
		cleared     bool
	}{
		{"copied@example.test", "hash-a", "copied@example.test", "hash-a", true},
		{"moved@example.test", "hash-b", "new-address@example.test", "hash-b", true},
		{"own@example.test", "hash-c", "own@example.test", "hash-d", false},
		{"website-only@example.test", "hash-e", "", "", false},
	}
	for _, tc := range cases {
		_, err := db.Exec(`INSERT INTO player_accounts (email, password_hash, email_verified_at) VALUES ($1, $2, now())`,
			tc.email, []byte(tc.accountHash))
		require.NoError(t, err)
		if tc.playerEmail == "" {
			continue
		}
		_, err = db.Exec(`INSERT INTO project_players (tenant_id, project_id, external_id, email, password_hash, email_verified_at)
			VALUES ($1, $2, $3, $4, $5, now())`, tenantID, projectID, tc.playerEmail, tc.playerEmail, []byte(tc.playerHash))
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
