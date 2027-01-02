//go:build integration

// e2e:bucket b

package migrate_test

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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

// asTenant runs stmt as the app role in one transaction of tenantID. A
// failed statement leaves no change.
func asTenant(t *testing.T, conn *sql.DB, tenantID int64, stmt string) error {
	t.Helper()
	return runAs(t, conn, "ggscale_app", fmt.Sprintf(`BEGIN; SET LOCAL app.tenant_id = '%d'; %s; COMMIT;`, tenantID, stmt))
}

// crossTenantRows are a tenant A with a connection that a fleet uses, and a
// tenant B with its own project.
type crossTenantRows struct {
	connectionRows
	otherTenantID int64
}

func insertCrossTenantRows(t *testing.T, conn *sql.DB) crossTenantRows {
	t.Helper()
	r := crossTenantRows{connectionRows: insertConnectionRows(t, conn, "tenant-a")}
	r.otherTenantID, _ = insertTenant(t, conn, "tenant-b")
	return r
}

func TestFleetConnectionsMigration_should_let_the_app_role_add_a_connection_to_its_own_project(t *testing.T) {
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	r := insertCrossTenantRows(t, conn)

	err := asTenant(t, conn, r.tenantID, fmt.Sprintf(
		`INSERT INTO fleet_connections (id, tenant_id, project_id, name, plugin) VALUES (nextval('fleet_connections_id_seq'), %d, %d, 'second', 'agones')`,
		r.tenantID, r.projectID))

	assert.NoError(t, err)
}

// A tenant must not learn which connection ids of another tenant exist: an
// id of another tenant and an id that does not exist give the same error.
func TestFleetConnectionsMigration_should_not_tell_a_connection_of_another_tenant_from_a_missing_one(t *testing.T) {
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	r := insertCrossTenantRows(t, conn)
	insert := `INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES (%d, %d, 'probe', 'plugin:agones', %d)`

	existing := asTenant(t, conn, r.otherTenantID, fmt.Sprintf(insert, r.otherTenantID, r.projectID, r.connectionID))
	missing := asTenant(t, conn, r.otherTenantID, fmt.Sprintf(insert, r.otherTenantID, r.projectID, r.connectionID+1000000))

	require.Error(t, existing)
	assert.Equal(t, missing.Error(), existing.Error())
}

// The down file must not turn a fleet or a live server of a connection into
// a platform default one for the release before.
func TestFleetConnectionsMigration_down_should_refuse_while_a_connection_is_in_use(t *testing.T) {
	cases := map[string]func(conn *sql.DB, r connectionRows) error{
		"fleet on a connection": func(conn *sql.DB, r connectionRows) error {
			_, err := conn.Exec(`UPDATE game_server_allocations SET released_at = now() WHERE id = $1`, r.allocID)
			return err
		},
		"live allocation on a connection": func(conn *sql.DB, r connectionRows) error {
			_, err := conn.Exec(`UPDATE fleets SET connection_id = NULL WHERE id = $1`, r.fleetID)
			return err
		},
	}
	for name, clear := range cases {
		t.Run(name, func(t *testing.T) {
			dsn := startPostgres(t)
			require.NoError(t, migrateAll(dsn, migrationsDir(t)))
			conn := openDB(t, dsn)
			r := insertConnectionRows(t, conn, "in-use")
			err := clear(conn, r)
			require.NoError(t, err)
			execMigrationFile(t, conn, "0101_fleets_connection_idx.down.sql")
			execMigrationFile(t, conn, "0100_game_server_allocations_connection_idx.down.sql")

			_, err = conn.Exec(migrationText(t, "0099_fleet_connections.down.sql"))

			assert.Equal(t, []any{true, true}, []any{err != nil, schemaState(t, conn)[0]})
		})
	}
}

func migrationText(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(migrationsDir(t), name)) // #nosec G304 -- test file
	require.NoError(t, err)
	return string(raw)
}

// A long transaction on one of the tables must not make the migration wait
// without end, with every reader of fleets waiting behind it.
func TestFleetConnectionsMigration_should_stop_waiting_for_a_lock_after_the_lock_timeout(t *testing.T) {
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0099")
	conn := openDB(t, dsn)
	holder, err := conn.Begin()
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Rollback() })
	_, err = holder.Exec(`LOCK TABLE fleets IN ACCESS SHARE MODE`)
	require.NoError(t, err)
	start := time.Now()
	done := make(chan error, 1)

	go func() { done <- migrateAll(dsn, migrationsDir(t)) }()

	var migrateErr error
	select {
	case migrateErr = <-done:
	case <-time.After(30 * time.Second):
		// The migration still waits: end the lock, so that it ends, and fail.
		_ = holder.Rollback()
		<-done
		t.Fatal("the migration waited more than 30s for the lock")
	}
	took := time.Since(start)
	require.NoError(t, holder.Rollback())
	assert.Equal(t, []any{true, true, false}, []any{migrateErr != nil, took > 8*time.Second, schemaState(t, conn)[0]})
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

// The migrations do not raise the floor past the Agones conversion rule: a
// rollback stays possible until a server turns the fleet connections on.
func TestUp_should_keep_the_release_floor_of_the_agones_conversion_rule(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)

	// Act
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))

	// Assert
	assert.Equal(t, 98, releaseFloor(t, openDB(t, dsn)))
}

func TestUp_should_start_a_release_that_does_not_bundle_the_fleet_connections(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	old, err := migrate.New(dsn, migrationsUpTo(t, 98))
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	// Act
	err = old.Up()

	// Assert
	assert.NoError(t, err)
}

// A host of the previous release ignores fleets.connection_id and would start
// the server of a connection fleet on the platform cluster. A server with the
// fleet connections on raises the floor, so such a host refuses to start.
func TestRaiseFloor_should_refuse_a_release_that_does_not_bundle_the_fleet_connections(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	raiseFleetConnectionsFloor(t, dsn)
	old, err := migrate.New(dsn, migrationsUpTo(t, 98))
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	// Act
	err = old.Up()

	// Assert
	assert.ErrorContains(t, err, "this release stops at 98")
}

func TestRaiseFloor_should_not_lower_a_higher_floor(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	_, err := conn.Exec(`UPDATE schema_compat SET min_bundled_version = $1`, migrate.FleetConnectionsFloor+5)
	require.NoError(t, err)
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	// Act
	err = r.RaiseFloor(migrate.FleetConnectionsFloor)

	// Assert
	assert.Equal(t, []any{nil, migrate.FleetConnectionsFloor + 5}, []any{err, releaseFloor(t, conn)})
}

// A fleet or a row names a connection only through the key to
// fleet_connections, and only a server with the fleet connections on writes
// that table. So a server with them off cannot write a connection_id.
func TestFleetConnectionsMigration_should_refuse_a_connection_id_with_no_connection(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)
	tenantID, projectID := insertTenant(t, conn, "no-conn")
	var fleetID int64
	require.NoError(t, conn.QueryRow(`INSERT INTO fleets (tenant_id, project_id, name, backend)
		VALUES ($1, $2, 'plain', 'plugin:example') RETURNING id`, tenantID, projectID).Scan(&fleetID))

	// Act
	_, fleetErr := conn.Exec(`UPDATE fleets SET connection_id = 4242 WHERE id = $1`, fleetID)
	_, allocErr := conn.Exec(`INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, region, status, connection_id)
		VALUES ($1, $2, $3, 'plugin:example', 'eu', 'pending', 4242)`, tenantID, projectID, fleetID)

	// Assert
	assert.Equal(t, []bool{true, true}, []bool{isForeignKeyViolation(fleetErr), isForeignKeyViolation(allocErr)}, fmt.Sprint(fleetErr, allocErr))
}

func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// raiseFleetConnectionsFloor migrates the database and raises the floor as a
// server with the fleet connections on does at its start.
func raiseFleetConnectionsFloor(t *testing.T, dsn string) {
	t.Helper()
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Up())
	require.NoError(t, r.RaiseFloor(migrate.FleetConnectionsFloor))
}

// schemaState is what the fleet connection migrations add.
func schemaState(t *testing.T, conn *sql.DB) []any {
	t.Helper()
	var table, fleetColumn, allocColumn bool
	var casbinRows, stopColumns, projectKeys int
	require.NoError(t, conn.QueryRow(`SELECT to_regclass('fleet_connections') IS NOT NULL`).Scan(&table))
	require.NoError(t, conn.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'fleets' AND column_name = 'connection_id')`).Scan(&fleetColumn))
	require.NoError(t, conn.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'game_server_allocations' AND column_name = 'connection_id')`).Scan(&allocColumn))
	require.NoError(t, conn.QueryRow(`SELECT count(*) FROM casbin_rule WHERE v2 = 'project:*:fleet_connection'`).Scan(&casbinRows))
	require.NoError(t, conn.QueryRow(`SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'game_server_allocations' AND column_name IN ('stop_failures', 'stop_failed_at')`).Scan(&stopColumns))
	require.NoError(t, conn.QueryRow(`SELECT count(*) FROM pg_constraint
		WHERE conname IN ('fleets_project_tenant_fkey', 'game_server_allocations_project_tenant_fkey')`).Scan(&projectKeys))
	return []any{table, fleetColumn, allocColumn, casbinRows, stopColumns, projectKeys}
}

// The keys of fleets and rows to a project of their own tenant do not scan
// the rows of earlier releases, so a mixed row of an earlier release does not
// stop the migration. New rows are checked.
func TestFleetConnectionsMigration_should_add_the_project_keys_not_valid(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0099")
	conn := openDB(t, dsn)
	tenantA, _ := insertTenant(t, conn, "keys-a")
	_, projectB := insertTenant(t, conn, "keys-b")
	var fleetID int64
	require.NoError(t, conn.QueryRow(`INSERT INTO fleets (tenant_id, project_id, name, backend)
		VALUES ($1, $2, 'mixed', 'plugin:example') RETURNING id`, tenantA, projectB).Scan(&fleetID))

	// Act
	err := migrateAll(dsn, migrationsDir(t))
	_, newErr := conn.Exec(`INSERT INTO fleets (tenant_id, project_id, name, backend)
		VALUES ($1, $2, 'mixed-new', 'plugin:example')`, tenantA, projectB)
	var validated []bool
	rows, qerr := conn.Query(`SELECT convalidated FROM pg_constraint
		WHERE conname IN ('fleets_project_tenant_fkey', 'game_server_allocations_project_tenant_fkey') ORDER BY conname`)
	require.NoError(t, qerr)
	for rows.Next() {
		var v bool
		require.NoError(t, rows.Scan(&v))
		validated = append(validated, v)
	}
	require.NoError(t, rows.Err())

	// Assert
	assert.Equal(t, []any{nil, true, []bool{false, false}}, []any{err, newErr != nil, validated})
}

// The down files are for development and the migration tests, not a way back
// to an earlier release: the floor that a server raised stays.
func TestFleetConnectionsMigration_down_should_remove_the_schema_and_keep_the_floor(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	raiseFleetConnectionsFloor(t, dsn)
	conn := openDB(t, dsn)
	r := insertConnectionRows(t, conn, "down")
	_, err := conn.Exec(`UPDATE game_server_allocations SET released_at = now() WHERE id = $1`, r.allocID)
	require.NoError(t, err)
	_, err = conn.Exec(`UPDATE fleets SET connection_id = NULL WHERE id = $1`, r.fleetID)
	require.NoError(t, err)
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
		[]any{[]any{false, false, false, 0, 0, 0}, true, 1, 101},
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
	assert.Equal(t, []any{true, true, true, 3, 2, 2}, schemaState(t, conn))
}
