//go:build integration

// e2e:bucket b

package migrate_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/migrate"
)

// Migration 0067 changes no row. The function (0069) reads the kind of an old
// player from two exact events in its history: the custom-token sign-in that
// made it, and a Steam link. A later custom-token event says nothing: the
// previous release let a custom token sign in to any existing id. The form of
// the id decides for the rest.
func TestIdentityKind_should_read_the_kind_of_an_old_player_from_its_history(t *testing.T) {
	// Arrange: the newest schema with 0069, 0068 and 0067 undone, and rows in the old shape.
	dsn := startPostgres(t)
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Up())
	db := openDB(t, dsn)
	execMigrationFile(t, db, "0069_identity_kind_history_events.down.sql")
	execMigrationFile(t, db, "0068_identity_kind_unset_index.down.sql")
	execMigrationFile(t, db, "0067_identity_kind.down.sql")

	var tenantID, projectID int64
	require.NoError(t, db.QueryRow(`INSERT INTO tenants (name) VALUES ('kinds') RETURNING id`).Scan(&tenantID))
	require.NoError(t, db.QueryRow(`INSERT INTO projects (tenant_id, name) VALUES ($1, 'p') RETURNING id`, tenantID).Scan(&projectID))
	const hex32 = "0123456789abcdef0123456789abcde"
	cases := []struct {
		externalID string
		events     []string // in time order; the first is from the transaction that made the player, "" when no sign-in made it
		want       string
	}{
		{"anon_" + hex32 + "1", []string{"auth.anonymous"}, "generated"},
		{"anon_" + hex32 + "2", []string{"auth.custom_token"}, "custom"},
		{"steam:76561197960265001", []string{"auth.custom_token"}, "custom"},
		{"steam:76561197960265002", []string{"auth.steam"}, "steam"},
		{"steam:76561197960265003", []string{"auth.anonymous", "auth.link_steam"}, "steam"},
		{"anon_" + hex32 + "3", []string{"auth.anonymous", "auth.custom_token"}, "generated"},
		{"user_" + hex32 + "4", nil, "generated"},
		{"user_" + hex32 + "5", []string{"", "auth.custom_token"}, "generated"},
		{"steam:76561197960265004", []string{"", "auth.custom_token", "auth.link_steam"}, "steam"},
		{"steam:76561197960265005", []string{"auth.custom_token", "auth.link_steam"}, "steam"},
		{"steam:76561197960265006", []string{"auth.steam", "auth.custom_token"}, "steam"},
		{"user_1001", nil, "custom"},
		{"studio-1", []string{"auth.custom_token", "auth.refresh"}, "custom"},
	}
	ids := make([]int64, len(cases))
	start := time.Now().Add(-time.Hour)
	for i, tc := range cases {
		require.NoError(t, db.QueryRow(
			`INSERT INTO project_players (tenant_id, project_id, external_id, created_at) VALUES ($1, $2, $3, $4) RETURNING id`,
			tenantID, projectID, tc.externalID, start).Scan(&ids[i]))
		for n, action := range tc.events {
			if action == "" {
				continue
			}
			_, err := db.Exec(
				`INSERT INTO audit_log (tenant_id, actor_user_id, action, occurred_at) VALUES ($1, $2, $3, $4)`,
				tenantID, ids[i], action, start.Add(time.Duration(n)*time.Minute))
			require.NoError(t, err)
		}
	}

	// Act
	execMigrationFile(t, db, "0067_identity_kind.up.sql")
	execMigrationFile(t, db, "0068_identity_kind_unset_index.up.sql")
	execMigrationFile(t, db, "0069_identity_kind_history_events.up.sql")

	// Assert
	got := make([]string, len(cases))
	want := make([]string, len(cases))
	for i, tc := range cases {
		require.NoError(t, db.QueryRow(
			`SELECT player_identity_kind_from_history(tenant_id, id, external_id) FROM project_players WHERE id = $1`,
			ids[i]).Scan(&got[i]))
		want[i] = tc.want
	}
	var stored int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM project_players WHERE identity_kind IS NOT NULL`).Scan(&stored))
	assert.Equal(t, want, got)
	assert.Equal(t, 0, stored, "the migration stores nothing; the hourly sweep does")
}
