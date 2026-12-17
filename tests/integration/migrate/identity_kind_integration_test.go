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

// Migrations 0067 and 0068 read the kind of each old player from its history:
// the first sign-in event that made it. The form of the id decides only for a
// player with no such event.
func TestIdentityKind_backfill_should_read_the_kind_from_the_history_of_the_player(t *testing.T) {
	// Arrange: the newest schema with 0068 and 0067 undone, and rows in the old shape.
	dsn := startPostgres(t)
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Up())
	db := openDB(t, dsn)
	execMigrationFile(t, db, "0068_identity_kind_backfill.down.sql")
	execMigrationFile(t, db, "0067_identity_kind.down.sql")

	var tenantID, projectID int64
	require.NoError(t, db.QueryRow(`INSERT INTO tenants (name) VALUES ('kinds') RETURNING id`).Scan(&tenantID))
	require.NoError(t, db.QueryRow(`INSERT INTO projects (tenant_id, name) VALUES ($1, 'p') RETURNING id`, tenantID).Scan(&projectID))
	const hex32 = "0123456789abcdef0123456789abcde"
	cases := []struct {
		externalID string
		events     []string // in time order
		want       string
	}{
		{"anon_" + hex32 + "1", []string{"auth.anonymous"}, "generated"},
		{"anon_" + hex32 + "2", []string{"auth.custom_token"}, "custom"},
		{"steam:76561197960265001", []string{"auth.custom_token"}, "custom"},
		{"steam:76561197960265002", []string{"auth.steam"}, "steam"},
		{"steam:76561197960265003", []string{"auth.anonymous", "auth.link_steam"}, "steam"},
		{"anon_" + hex32 + "3", []string{"auth.anonymous", "auth.custom_token"}, "generated"},
		{"user_" + hex32 + "4", nil, "generated"},
		{"user_1001", nil, "custom"},
		{"studio-1", []string{"auth.custom_token", "auth.refresh"}, "custom"},
	}
	ids := make([]int64, len(cases))
	start := time.Now().Add(-time.Hour)
	for i, tc := range cases {
		require.NoError(t, db.QueryRow(
			`INSERT INTO project_players (tenant_id, project_id, external_id) VALUES ($1, $2, $3) RETURNING id`,
			tenantID, projectID, tc.externalID).Scan(&ids[i]))
		for n, action := range tc.events {
			_, err := db.Exec(
				`INSERT INTO audit_log (tenant_id, actor_user_id, action, occurred_at) VALUES ($1, $2, $3, $4)`,
				tenantID, ids[i], action, start.Add(time.Duration(n)*time.Minute))
			require.NoError(t, err)
		}
	}

	// Act
	execMigrationFile(t, db, "0067_identity_kind.up.sql")
	execMigrationFile(t, db, "0068_identity_kind_backfill.up.sql")

	// Assert
	got := make([]string, len(cases))
	want := make([]string, len(cases))
	for i, tc := range cases {
		require.NoError(t, db.QueryRow(`SELECT identity_kind FROM project_players WHERE id = $1`, ids[i]).Scan(&got[i]))
		want[i] = tc.want
	}
	assert.Equal(t, want, got)
}
