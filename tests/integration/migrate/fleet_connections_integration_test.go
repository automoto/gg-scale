//go:build integration

// e2e:bucket b

package migrate_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/migrate"
)

// connectionRows are one project with a connection, a fleet on it and an
// allocation on it.
type connectionRows struct {
	tenantID, projectID int64
	connectionID        int64
	fleetID, allocID    int64
}

func insertConnection(t *testing.T, conn *sql.DB, tenantID, projectID int64, name string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, conn.QueryRow(`
		INSERT INTO fleet_connections (id, tenant_id, project_id, name, plugin)
		VALUES (nextval('fleet_connections_id_seq'), $1, $2, $3, 'agones') RETURNING id`,
		tenantID, projectID, name).Scan(&id))
	return id
}

func insertConnectionRows(t *testing.T, conn *sql.DB, name string) connectionRows {
	t.Helper()
	var r connectionRows
	r.tenantID, r.projectID = insertTenant(t, conn, name)
	r.connectionID = insertConnection(t, conn, r.tenantID, r.projectID, "own")
	require.NoError(t, conn.QueryRow(`
		INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id)
		VALUES ($1, $2, 'doomerang', 'plugin:agones', $3) RETURNING id`,
		r.tenantID, r.projectID, r.connectionID).Scan(&r.fleetID))
	require.NoError(t, conn.QueryRow(`
		INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status, connection_id)
		VALUES ($1, $2, $3, 'plugin:agones', 'ready', $4) RETURNING id`,
		r.tenantID, r.projectID, r.fleetID, r.connectionID).Scan(&r.allocID))
	return r
}

// rowsLeft counts the connection, fleet and allocation rows of a project.
func rowsLeft(t *testing.T, conn *sql.DB, projectID int64) []int {
	t.Helper()
	out := make([]int, 0, 3)
	for _, table := range []string{"fleet_connections", "fleets", "game_server_allocations"} {
		var n int
		require.NoError(t, conn.QueryRow(`SELECT count(*) FROM `+table+` WHERE project_id = $1`, projectID).Scan(&n))
		out = append(out, n)
	}
	return out
}

func TestMigrations_project_and_tenant_delete_should_remove_connections_fleets_and_allocations(t *testing.T) {
	tests := []struct {
		name   string
		delete func(conn *sql.DB, r connectionRows) error
	}{
		{"project", func(conn *sql.DB, r connectionRows) error {
			_, err := conn.Exec(`DELETE FROM projects WHERE id = $1`, r.projectID)
			return err
		}},
		{"tenant", func(conn *sql.DB, r connectionRows) error {
			_, err := conn.Exec(`DELETE FROM tenants WHERE id = $1`, r.tenantID)
			return err
		}},
	}
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			r := insertConnectionRows(t, conn, "cascade-"+tt.name)

			// Act
			err := tt.delete(conn, r)

			// Assert
			assert.Equal(t, []any{nil, []int{0, 0, 0}}, []any{err, rowsLeft(t, conn, r.projectID)})
		})
	}
}

// A fleet or an allocation of one project must not name a connection of
// another project. The composite foreign keys refuse it in SQL.
func TestFleetConnectionsMigration_should_refuse_a_connection_of_another_project(t *testing.T) {
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	r := insertConnectionRows(t, conn, "own")
	otherTenantID, otherProjectID := insertTenant(t, conn, "other")
	var otherFleetID int64
	require.NoError(t, conn.QueryRow(`INSERT INTO fleets (tenant_id, project_id, name, backend)
		VALUES ($1, $2, 'plain', 'plugin:agones') RETURNING id`, otherTenantID, otherProjectID).Scan(&otherFleetID))
	tests := []struct {
		name, sql, constraint string
		args                  []any
	}{
		{"fleet", `INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id)
			VALUES ($1, $2, 'stolen', 'plugin:agones', $3)`, "fleets_connection_fkey",
			[]any{otherTenantID, otherProjectID, r.connectionID}},
		{"allocation", `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status, connection_id)
			VALUES ($1, $2, $4, 'plugin:agones', 'ready', $3)`, "game_server_allocations_connection_fkey",
			[]any{otherTenantID, otherProjectID, r.connectionID, otherFleetID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			_, err := conn.Exec(tt.sql, tt.args...)

			// Assert
			assert.ErrorContains(t, err, tt.constraint)
		})
	}
}

func TestFleetConnectionsMigration_should_force_row_level_security_with_one_tenant_policy(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)

	// Act
	var enabled, forced bool
	require.NoError(t, conn.QueryRow(`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = 'fleet_connections'::regclass`).Scan(&enabled, &forced))
	var qual, check string
	require.NoError(t, conn.QueryRow(`SELECT qual, with_check FROM pg_policies WHERE tablename = 'fleet_connections'`).Scan(&qual, &check))

	// Assert
	want := "(tenant_id = (NULLIF(current_setting('app.tenant_id'::text, true), ''::text))::bigint)"
	assert.Equal(t, []any{true, true, 1, want, want}, []any{enabled, forced, policyCount(t, dsn, "fleet_connections"), qual, check})
}

// A delete of a connection is soft: it clears the credentials and keeps the
// row that old allocations name. So the app role has no DELETE.
func TestFleetConnectionsMigration_should_grant_the_app_role_select_insert_update_and_no_delete(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)

	// Act
	rows, err := conn.Query(`SELECT privilege_type FROM information_schema.role_table_grants
		WHERE grantee = 'ggscale_app' AND table_name = 'fleet_connections' ORDER BY privilege_type`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var p string
		require.NoError(t, rows.Scan(&p))
		got = append(got, p)
	}
	require.NoError(t, rows.Err())
	var usage bool
	require.NoError(t, conn.QueryRow(`SELECT has_sequence_privilege('ggscale_app', 'fleet_connections_id_seq', 'USAGE')`).Scan(&usage))

	// Assert
	assert.Equal(t, []any{[]string{"INSERT", "SELECT", "UPDATE"}, true}, []any{got, usage})
}

func TestFleetConnectionsMigration_should_build_valid_connection_indexes(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)

	// Act
	var valid []bool
	for _, index := range []string{"game_server_allocations_connection_live_idx", "fleets_connection_live_idx"} {
		var v bool
		require.NoError(t, conn.QueryRow(`SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass`, index).Scan(&v))
		valid = append(valid, v)
	}

	// Assert
	assert.Equal(t, []bool{true, true}, valid)
}

// The rows of the previous release keep working: they have no connection,
// which means the platform default.
func TestUp_should_migrate_the_rows_of_the_previous_release_to_the_platform_default(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0099")
	conn := openDB(t, dsn)
	tenantID, projectID := insertTenant(t, conn, "previous")
	var fleetID int64
	require.NoError(t, conn.QueryRow(`INSERT INTO fleets (tenant_id, project_id, name, backend)
		VALUES ($1, $2, 'old', 'plugin:agones') RETURNING id`, tenantID, projectID).Scan(&fleetID))
	allocID := insertAllocation(t, conn, agonesRows{tenantID: tenantID, projectID: projectID}, fleetID, "plugin:agones", "allocated", false)
	insertGrant(t, conn, tenantID, nil, "fleet_plugin_backend", true)

	// Act
	err := migrateAll(dsn, migrationsDir(t))

	// Assert
	var fleetConn, allocConn sql.NullInt64
	require.NoError(t, conn.QueryRow(`SELECT connection_id FROM fleets WHERE id = $1`, fleetID).Scan(&fleetConn))
	require.NoError(t, conn.QueryRow(`SELECT connection_id FROM game_server_allocations WHERE id = $1`, allocID).Scan(&allocConn))
	version, dirty := schemaVersion(t, conn)
	assert.Equal(t,
		[]any{nil, false, false, latestMigrationVersion(t), false},
		[]any{err, fleetConn.Valid, allocConn.Valid, version, dirty})
}

// A host of the previous release ignores fleets.connection_id and would start
// the server of a connection fleet on the platform cluster, so the first
// file raises the floor past every release before it.
func TestUp_should_raise_the_release_floor_with_the_fleet_connections_table(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)

	// Act
	migrateBefore(t, dsn, "0100")

	// Assert
	assert.Equal(t, 101, releaseFloor(t, openDB(t, dsn)))
}

func TestUp_should_refuse_a_release_that_does_not_bundle_the_fleet_connections(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	old, err := migrate.New(dsn, migrationsUpTo(t, 98))
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	// Act
	err = old.Up()

	// Assert
	assert.ErrorContains(t, err, "this release stops at 98")
}

func TestUp_should_accept_a_fleet_connections_grant_and_request(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	tenantID, _ := insertTenant(t, conn, "grant")

	// Act
	_, grantErr := conn.Exec(`INSERT INTO feature_grants (tenant_id, feature, enabled, reason)
		VALUES ($1, 'fleet_connections', true, 'set by the test')`, tenantID)
	_, requestErr := conn.Exec(`INSERT INTO tenant_change_requests (tenant_id, kind, feature, status)
		VALUES ($1, 'feature', 'fleet_connections', 'pending')`, tenantID)

	// Assert
	assert.Equal(t, []error{nil, nil}, []error{grantErr, requestErr})
}

// schemaState is what the fleet connection migrations add.
func schemaState(t *testing.T, conn *sql.DB) []any {
	t.Helper()
	var table, fleetColumn, allocColumn bool
	var casbinRows int
	require.NoError(t, conn.QueryRow(`SELECT to_regclass('fleet_connections') IS NOT NULL`).Scan(&table))
	require.NoError(t, conn.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'fleets' AND column_name = 'connection_id')`).Scan(&fleetColumn))
	require.NoError(t, conn.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'game_server_allocations' AND column_name = 'connection_id')`).Scan(&allocColumn))
	require.NoError(t, conn.QueryRow(`SELECT count(*) FROM casbin_rule WHERE v2 = 'project:*:fleet_connection'`).Scan(&casbinRows))
	return []any{table, fleetColumn, allocColumn, casbinRows}
}

// The down files are for development and the migration tests, not a way back
// to an earlier release: the floor stays.
func TestFleetConnectionsMigration_down_should_remove_the_schema_and_keep_the_floor(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	r := insertConnectionRows(t, conn, "down")
	insertGrant(t, conn, r.tenantID, nil, "fleet_connections", true)
	insertFeatureRequest(t, conn, r.tenantID, "fleet_connections", "pending")

	// Act
	execMigrationFile(t, conn, "0101_fleets_connection_idx.down.sql")
	execMigrationFile(t, conn, "0100_game_server_allocations_connection_idx.down.sql")
	execMigrationFile(t, conn, "0099_fleet_connections.down.sql")

	// Assert
	_, checkErr := conn.Exec(`INSERT INTO feature_grants (tenant_id, feature, enabled, reason)
		VALUES ($1, 'fleet_connections', true, 'after down')`, r.tenantID)
	var fleets int
	require.NoError(t, conn.QueryRow(`SELECT count(*) FROM fleets WHERE id = $1`, r.fleetID).Scan(&fleets))
	assert.Equal(t,
		[]any{[]any{false, false, false, 0}, true, 1, 101},
		[]any{schemaState(t, conn), checkErr != nil, fleets, releaseFloor(t, conn)})
}

func TestFleetConnectionsMigration_should_apply_again_after_the_down_files(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	execMigrationFile(t, conn, "0101_fleets_connection_idx.down.sql")
	execMigrationFile(t, conn, "0100_game_server_allocations_connection_idx.down.sql")
	execMigrationFile(t, conn, "0099_fleet_connections.down.sql")

	// Act
	execMigrationFile(t, conn, "0099_fleet_connections.up.sql")
	execMigrationFile(t, conn, "0100_game_server_allocations_connection_idx.up.sql")
	execMigrationFile(t, conn, "0101_fleets_connection_idx.up.sql")

	// Assert
	assert.Equal(t, []any{true, true, true, 3}, schemaState(t, conn))
}
