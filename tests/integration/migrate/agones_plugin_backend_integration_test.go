//go:build integration

// e2e:bucket b

package migrate_test

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	fleetbuild "github.com/automoto/gg-scale/internal/fleet/build"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

// agonesRows are the rows that a database of the previous release holds for
// one tenant that uses the Agones backend.
type agonesRows struct {
	tenantID, projectID       int64
	fleetID, otherFleetID     int64
	liveAllocID, endedAllocID int64
	otherAllocID              int64
}

// beforeAgonesPlugin returns a database at the schema before the Agones
// plugin migrations, with the rows of the previous release in it.
func beforeAgonesPlugin(t *testing.T) (string, *sql.DB, agonesRows) {
	t.Helper()
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0096")
	conn := openDB(t, dsn)
	var r agonesRows
	r.tenantID, r.projectID = insertTenant(t, conn, "agones")
	require.NoError(t, conn.QueryRow(`
		INSERT INTO fleets (tenant_id, project_id, name, backend, config)
		VALUES ($1, $2, 'doomerang', 'agones', '{"fleet_name": "doomerang"}') RETURNING id`,
		r.tenantID, r.projectID).Scan(&r.fleetID))
	require.NoError(t, conn.QueryRow(`
		INSERT INTO fleets (tenant_id, project_id, name, backend) VALUES ($1, $2, 'ovh', 'plugin:ovh') RETURNING id`,
		r.tenantID, r.projectID).Scan(&r.otherFleetID))
	r.liveAllocID = insertAllocation(t, conn, r, r.fleetID, "agones", "allocated", false)
	r.endedAllocID = insertAllocation(t, conn, r, r.fleetID, "agones", "shutdown", true)
	r.otherAllocID = insertAllocation(t, conn, r, r.otherFleetID, "plugin:ovh", "allocated", false)
	return dsn, conn, r
}

func insertTenant(t *testing.T, conn *sql.DB, name string) (tenantID, projectID int64) {
	t.Helper()
	require.NoError(t, conn.QueryRow(`INSERT INTO tenants (name) VALUES ($1) RETURNING id`, name).Scan(&tenantID))
	require.NoError(t, conn.QueryRow(`INSERT INTO projects (tenant_id, name) VALUES ($1, 'p') RETURNING id`,
		tenantID).Scan(&projectID))
	return tenantID, projectID
}

func insertAllocation(t *testing.T, conn *sql.DB, r agonesRows, fleetID int64, backend, status string, ended bool) int64 {
	t.Helper()
	var id int64
	require.NoError(t, conn.QueryRow(`
		INSERT INTO game_server_allocations
			(tenant_id, project_id, fleet_id, backend, backend_ref, address, status, metadata, released_at)
		VALUES ($1, $2, $3, $4, 'default/gs-old', '10.0.0.1:7777', $5::allocation_status,
			'{"ggscale.dev/resolution-id": "mm_old"}', CASE WHEN $6 THEN now() END)
		RETURNING id`,
		r.tenantID, r.projectID, fleetID, backend, status, ended).Scan(&id))
	return id
}

func insertGrant(t *testing.T, conn *sql.DB, tenantID int64, projectID *int64, feature string, enabled bool) {
	t.Helper()
	_, err := conn.Exec(`INSERT INTO feature_grants (tenant_id, project_id, feature, enabled, reason)
		VALUES ($1, $2, $3, $4, 'set by the test')`, tenantID, projectID, feature, enabled)
	require.NoError(t, err)
}

func insertFeatureRequest(t *testing.T, conn *sql.DB, tenantID int64, feature, status string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, conn.QueryRow(`
		INSERT INTO tenant_change_requests (tenant_id, kind, feature, status) VALUES ($1, 'feature', $2, $3) RETURNING id`,
		tenantID, feature, status).Scan(&id))
	return id
}

func backendOf(t *testing.T, conn *sql.DB, table string, id int64) string {
	t.Helper()
	var backend string
	require.NoError(t, conn.QueryRow(`SELECT backend FROM `+table+` WHERE id = $1`, id).Scan(&backend))
	return backend
}

// grantState returns "enabled", "disabled" or "none" for each grant row of
// the feature at the scope, so a test also sees a duplicate row.
func grantState(t *testing.T, conn *sql.DB, tenantID int64, projectID *int64, feature string) []string {
	t.Helper()
	rows, err := conn.Query(`SELECT enabled FROM feature_grants
		WHERE tenant_id = $1 AND project_id IS NOT DISTINCT FROM $2 AND feature = $3`, tenantID, projectID, feature)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var enabled bool
		require.NoError(t, rows.Scan(&enabled))
		out = append(out, map[bool]string{true: "enabled", false: "disabled"}[enabled])
	}
	require.NoError(t, rows.Err())
	if len(out) == 0 {
		return []string{"none"}
	}
	return out
}

func insertAdmin(t *testing.T, conn *sql.DB) int64 {
	t.Helper()
	var id int64
	require.NoError(t, conn.QueryRow(
		`INSERT INTO control_panel_users (email, email_verified_at) VALUES ('operator@example.com', now()) RETURNING id`).Scan(&id))
	return id
}

// grantRow returns enabled, reason and approver of the tenant grant.
func grantRow(t *testing.T, conn *sql.DB, tenantID int64, feature string) []any {
	t.Helper()
	var enabled bool
	var reason string
	var approver int64
	require.NoError(t, conn.QueryRow(`SELECT enabled, reason, approved_by_control_panel_user_id FROM feature_grants
		WHERE tenant_id = $1 AND project_id IS NULL AND feature = $2`, tenantID, feature).Scan(&enabled, &reason, &approver))
	return []any{enabled, reason, approver}
}

func requestFeature(t *testing.T, conn *sql.DB, id int64) []string {
	t.Helper()
	var feature, status string
	require.NoError(t, conn.QueryRow(`SELECT feature, status FROM tenant_change_requests WHERE id = $1`, id).Scan(&feature, &status))
	return []string{feature, status}
}

func TestAgonesPluginMigration_should_move_the_rows_to_the_plugin(t *testing.T) {
	// Arrange
	dsn, conn, r := beforeAgonesPlugin(t)
	project := &r.projectID
	insertGrant(t, conn, r.tenantID, nil, "fleet_agones_backend", true)
	insertGrant(t, conn, r.tenantID, project, "fleet_agones_backend", true)
	bothID, _ := insertTenant(t, conn, "both")
	insertGrant(t, conn, bothID, nil, "fleet_agones_backend", true)
	insertGrant(t, conn, bothID, nil, "fleet_plugin_backend", true)
	pluginOffID, _ := insertTenant(t, conn, "plugin-off")
	insertGrant(t, conn, pluginOffID, nil, "fleet_agones_backend", true)
	adminID := insertAdmin(t, conn)
	_, err := conn.Exec(`INSERT INTO feature_grants (tenant_id, feature, enabled, approved_by_control_panel_user_id, reason)
		VALUES ($1, 'fleet_plugin_backend', false, $2, 'denied by the operator')`, pluginOffID, adminID)
	require.NoError(t, err)
	agonesOffID, _ := insertTenant(t, conn, "agones-off")
	insertGrant(t, conn, agonesOffID, nil, "fleet_agones_backend", false)
	pendingID := insertFeatureRequest(t, conn, r.tenantID, "fleet_agones_backend", "pending")
	approvedID := insertFeatureRequest(t, conn, bothID, "fleet_agones_backend", "approved")
	duplicateID := insertFeatureRequest(t, conn, pluginOffID, "fleet_agones_backend", "pending")
	keptID := insertFeatureRequest(t, conn, pluginOffID, "fleet_plugin_backend", "pending")
	_, err = conn.Exec(`SELECT setval('game_server_allocations_id_seq', 54321)`)
	require.NoError(t, err)
	farAllocID := insertAllocation(t, conn, r, r.fleetID, "agones", "allocated", false)

	// Act
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))

	// Assert
	t.Run("should_rename_the_agones_fleet", func(t *testing.T) {
		assert.Equal(t, "plugin:agones", backendOf(t, conn, "fleets", r.fleetID))
	})
	t.Run("should_keep_the_fleet_of_another_plugin", func(t *testing.T) {
		assert.Equal(t, "plugin:ovh", backendOf(t, conn, "fleets", r.otherFleetID))
	})
	t.Run("should_rename_the_live_allocation", func(t *testing.T) {
		assert.Equal(t, "plugin:agones", backendOf(t, conn, "game_server_allocations", r.liveAllocID))
	})
	t.Run("should_rename_the_ended_allocation", func(t *testing.T) {
		assert.Equal(t, "plugin:agones", backendOf(t, conn, "game_server_allocations", r.endedAllocID))
	})
	t.Run("should_rename_an_allocation_in_a_later_batch", func(t *testing.T) {
		assert.Equal(t, "plugin:agones", backendOf(t, conn, "game_server_allocations", farAllocID))
	})
	t.Run("should_keep_the_allocation_of_another_plugin", func(t *testing.T) {
		assert.Equal(t, "plugin:ovh", backendOf(t, conn, "game_server_allocations", r.otherAllocID))
	})
	t.Run("should_give_the_plugin_grant_at_tenant_scope", func(t *testing.T) {
		assert.Equal(t, []string{"enabled"}, grantState(t, conn, r.tenantID, nil, "fleet_plugin_backend"))
	})
	t.Run("should_give_the_plugin_grant_at_project_scope", func(t *testing.T) {
		assert.Equal(t, []string{"enabled"}, grantState(t, conn, r.tenantID, project, "fleet_plugin_backend"))
	})
	t.Run("should_keep_the_agones_grant", func(t *testing.T) {
		assert.Equal(t, []string{"enabled"}, grantState(t, conn, r.tenantID, nil, "fleet_agones_backend"))
	})
	t.Run("should_add_no_second_plugin_grant", func(t *testing.T) {
		assert.Equal(t, []string{"enabled"}, grantState(t, conn, bothID, nil, "fleet_plugin_backend"))
	})
	t.Run("should_keep_a_plugin_grant_that_is_off_as_the_operator_set_it", func(t *testing.T) {
		assert.Equal(t, []any{false, "denied by the operator", adminID}, grantRow(t, conn, pluginOffID, "fleet_plugin_backend"))
	})
	t.Run("should_give_no_plugin_grant_for_an_agones_grant_that_is_off", func(t *testing.T) {
		assert.Equal(t, []string{"none"}, grantState(t, conn, agonesOffID, nil, "fleet_plugin_backend"))
	})
	t.Run("should_convert_a_pending_request", func(t *testing.T) {
		assert.Equal(t, []string{"fleet_plugin_backend", "pending"}, requestFeature(t, conn, pendingID))
	})
	t.Run("should_keep_an_approved_request", func(t *testing.T) {
		assert.Equal(t, []string{"fleet_agones_backend", "approved"}, requestFeature(t, conn, approvedID))
	})
	t.Run("should_deny_a_pending_request_that_a_pending_plugin_request_replaces", func(t *testing.T) {
		assert.Equal(t, []string{"fleet_agones_backend", "denied"}, requestFeature(t, conn, duplicateID))
	})
	t.Run("should_keep_the_pending_plugin_request", func(t *testing.T) {
		assert.Equal(t, []string{"fleet_plugin_backend", "pending"}, requestFeature(t, conn, keptID))
	})
	t.Run("should_list_the_grants_of_the_tenant", func(t *testing.T) {
		assert.ElementsMatch(t, []string{"fleet_agones_backend", "fleet_plugin_backend"}, enabledFeatures(t, dsn, r.tenantID))
	})
}

func enabledFeatures(t *testing.T, dsn string, tenantID int64) []string {
	t.Helper()
	pool := appPool(t, dsn)
	var out []string
	ctx := db.WithTenant(context.Background(), tenantID)
	require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = sqlcgen.New(tx).ListTenantEnabledFeatures(ctx)
		return err
	}))
	return out
}

func appPool(t *testing.T, dsn string) *db.Pool {
	t.Helper()
	raw, err := pgxpool.New(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	return db.NewPool(raw)
}

// readmeLeftoverRenameSQL returns the SQL block that the README gives
// operators for the rows with the old name that a host of an earlier release
// wrote after the rename.
func readmeLeftoverRenameSQL(t *testing.T) string {
	t.Helper()
	readme, err := os.ReadFile(filepath.Join("..", "..", "..", "README.md"))
	require.NoError(t, err)
	_, block, found := strings.Cut(string(readme), "```sql\nBEGIN;\nSET LOCAL row_security = off;\nUPDATE fleets SET backend = 'plugin:agones'")
	require.True(t, found, "the README has no leftover rename block")
	block, _, found = strings.Cut(block, "```")
	require.True(t, found)
	return "BEGIN;\nSET LOCAL row_security = off;\nUPDATE fleets SET backend = 'plugin:agones'" + block
}

// createRole adds a login-less role that may read and change the two tables
// with a backend name.
func createRole(t *testing.T, conn *sql.DB, role, rls string) {
	t.Helper()
	_, err := conn.Exec(`CREATE ROLE ` + role + ` NOSUPERUSER ` + rls + `;
		GRANT SELECT, UPDATE ON TABLE fleets, game_server_allocations TO ` + role)
	require.NoError(t, err)
}

// runAs runs a SQL text as role on one connection, then ends any open
// transaction, so that a failed text leaves no change.
func runAs(t *testing.T, conn *sql.DB, role, text string) error {
	t.Helper()
	ctx := context.Background()
	c, err := conn.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	_, err = c.ExecContext(ctx, `SET ROLE `+role)
	require.NoError(t, err)
	runErr := func() error { _, err := c.ExecContext(ctx, text); return err }()
	_, err = c.ExecContext(ctx, `ROLLBACK`)
	require.NoError(t, err)
	_, err = c.ExecContext(ctx, `RESET ROLE`)
	require.NoError(t, err)
	return runErr
}

// leftoverAgonesRows gives a migrated database one fleet and two
// allocations with the old name, as a host of an earlier release writes
// them after the rename.
func leftoverAgonesRows(t *testing.T) (*sql.DB, agonesRows) {
	t.Helper()
	dsn, conn, r := beforeAgonesPlugin(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	_, err := conn.Exec(`UPDATE fleets SET backend = 'agones' WHERE id = $1`, r.fleetID)
	require.NoError(t, err)
	_, err = conn.Exec(`UPDATE game_server_allocations SET backend = 'agones' WHERE id IN ($1, $2)`, r.liveAllocID, r.endedAllocID)
	require.NoError(t, err)
	return conn, r
}

// leftoverBackends returns the backend of the fleet and of the three
// allocations of leftoverAgonesRows.
func leftoverBackends(t *testing.T, conn *sql.DB, r agonesRows) []string {
	t.Helper()
	return []string{
		backendOf(t, conn, "fleets", r.fleetID),
		backendOf(t, conn, "game_server_allocations", r.liveAllocID),
		backendOf(t, conn, "game_server_allocations", r.endedAllocID),
		backendOf(t, conn, "game_server_allocations", r.otherAllocID),
	}
}

func TestLeftoverRename_should_rename_the_old_agones_rows_as_a_role_that_bypasses_row_level_security(t *testing.T) {
	// Arrange
	conn, r := leftoverAgonesRows(t)
	createRole(t, conn, "leftover_migrator", "BYPASSRLS")

	// Act
	err := runAs(t, conn, "leftover_migrator", readmeLeftoverRenameSQL(t))

	// Assert
	assert.Equal(t,
		[]any{nil, []string{"plugin:agones", "plugin:agones", "plugin:agones", "plugin:ovh"}},
		[]any{err, leftoverBackends(t, conn, r)})
}

// The README block turns row level security off for its transaction, so a
// role that row level security applies to gets an error and changes nothing,
// and does not see a silent UPDATE 0.
func TestLeftoverRename_should_fail_and_change_nothing_as_a_role_without_the_row_level_security_bypass(t *testing.T) {
	for _, role := range []string{"ggscale_app", "leftover_app"} {
		t.Run(role, func(t *testing.T) {
			// Arrange
			conn, r := leftoverAgonesRows(t)
			if role == "leftover_app" {
				createRole(t, conn, role, "NOBYPASSRLS")
			}

			// Act
			err := runAs(t, conn, role, readmeLeftoverRenameSQL(t))

			// Assert
			assert.Equal(t,
				[]any{true, []string{"agones", "agones", "agones", "plugin:ovh"}},
				[]any{err != nil && strings.Contains(err.Error(), "row-level security"), leftoverBackends(t, conn, r)})
		})
	}
}

func TestAgonesPluginMigration_should_work_on_a_database_with_no_agones_rows(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0096")

	// Act
	err := migrateAll(dsn, migrationsDir(t))

	// Assert
	assert.NoError(t, err)
}

func TestAgonesPluginMigration_should_add_the_grants_one_time(t *testing.T) {
	// Arrange
	dsn, conn, r := beforeAgonesPlugin(t)
	insertGrant(t, conn, r.tenantID, nil, "fleet_agones_backend", true)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))

	// Act
	execMigrationFile(t, conn, "0096_agones_plugin_backend.up.sql")
	execMigrationFile(t, conn, "0097_agones_plugin_allocations.up.sql")

	// Assert
	assert.Equal(t, []string{"enabled"}, grantState(t, conn, r.tenantID, nil, "fleet_plugin_backend"))
}

func TestAgonesPluginMigration_down_should_restore_the_previous_rows(t *testing.T) {
	// Arrange
	dsn, conn, r := beforeAgonesPlugin(t)
	insertGrant(t, conn, r.tenantID, nil, "fleet_agones_backend", true)
	bothID, _ := insertTenant(t, conn, "both")
	insertGrant(t, conn, bothID, nil, "fleet_agones_backend", true)
	insertGrant(t, conn, bothID, nil, "fleet_plugin_backend", true)
	offID, _ := insertTenant(t, conn, "plugin-off")
	insertGrant(t, conn, offID, nil, "fleet_agones_backend", true)
	insertGrant(t, conn, offID, nil, "fleet_plugin_backend", false)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))

	// Act
	execMigrationFile(t, conn, "0097_agones_plugin_allocations.down.sql")
	execMigrationFile(t, conn, "0096_agones_plugin_backend.down.sql")

	// Assert
	t.Run("should_rename_the_fleet_back", func(t *testing.T) {
		assert.Equal(t, "agones", backendOf(t, conn, "fleets", r.fleetID))
	})
	t.Run("should_rename_the_allocations_back", func(t *testing.T) {
		assert.Equal(t, []string{"agones", "agones"}, []string{
			backendOf(t, conn, "game_server_allocations", r.liveAllocID),
			backendOf(t, conn, "game_server_allocations", r.endedAllocID),
		})
	})
	t.Run("should_keep_the_allocation_of_another_plugin", func(t *testing.T) {
		assert.Equal(t, "plugin:ovh", backendOf(t, conn, "game_server_allocations", r.otherAllocID))
	})
	t.Run("should_remove_the_copied_plugin_grant", func(t *testing.T) {
		assert.Equal(t, []string{"none"}, grantState(t, conn, r.tenantID, nil, "fleet_plugin_backend"))
	})
	t.Run("should_keep_a_plugin_grant_that_the_migration_did_not_add", func(t *testing.T) {
		assert.Equal(t, []string{"enabled"}, grantState(t, conn, bothID, nil, "fleet_plugin_backend"))
	})
	t.Run("should_keep_a_plugin_grant_that_is_off_and_existed_before", func(t *testing.T) {
		assert.Equal(t, []string{"disabled"}, grantState(t, conn, offID, nil, "fleet_plugin_backend"))
	})
}

// buildAgonesNamedPlugin builds the example plugin under the name of the
// Agones plugin, so the server starts it for FLEET_BACKEND=plugin:agones.
func buildAgonesNamedPlugin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "ggscale-fleet-agones"),
		"github.com/automoto/gg-scale/examples/ggscale-fleet-example")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build plugin: %s", out)
	return dir
}

func TestAgonesPluginMigration_should_let_the_plugin_manage_the_old_rows(t *testing.T) {
	// Arrange
	dsn, _, r := beforeAgonesPlugin(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	pool := appPool(t, dsn)
	backend, err := fleetbuild.New(fleetbuild.Config{
		Backend: "plugin:agones", PluginDir: buildAgonesNamedPlugin(t), AgonesNS: "default", AgonesProjectIsolation: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.(interface{ Close() error }).Close() })
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleet.NewPostgresFleetStore(pool, nil), backend,
		fleet.ManagerOptions{Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{}})
	ctx := db.WithTenant(context.Background(), r.tenantID)
	queries := func(fn func(q *sqlcgen.Queries) error) {
		t.Helper()
		require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error { return fn(sqlcgen.New(tx)) }))
	}

	// Act and Assert
	t.Run("should_count_the_live_allocation_for_the_limit", func(t *testing.T) {
		var n int64
		queries(func(q *sqlcgen.Queries) (err error) {
			n, err = q.CountLiveAllocationsOfBackend(ctx, sqlcgen.CountLiveAllocationsOfBackendParams{
				ProjectID: r.projectID, Backend: "plugin:agones",
			})
			return err
		})
		assert.Equal(t, int64(1), n)
	})
	t.Run("should_check_the_live_allocation", func(t *testing.T) {
		var ids []int64
		queries(func(q *sqlcgen.Queries) error {
			rows, err := q.ListAllocationsToCheck(ctx, sqlcgen.ListAllocationsToCheckParams{
				Backend: "plugin:agones", StaleAge: pgtype.Interval{Microseconds: (15 * time.Minute).Microseconds(), Valid: true},
			})
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			return err
		})
		assert.Equal(t, []int64{r.liveAllocID}, ids)
	})
	t.Run("should_find_the_label_of_the_ended_allocation", func(t *testing.T) {
		var ids []int64
		queries(func(q *sqlcgen.Queries) error {
			rows, err := q.ListEndedAllocationLabels(ctx, sqlcgen.ListEndedAllocationLabelsParams{
				Backend: "plugin:agones", Labels: []string{"mm_old"},
			})
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			return err
		})
		assert.Equal(t, []int64{r.endedAllocID}, ids)
	})
	t.Run("should_allocate_on_the_old_fleet", func(t *testing.T) {
		alloc, err := mgr.Allocate(ctx, fleet.AllocationRequest{
			TenantID: r.tenantID, ProjectID: r.projectID, FleetID: r.fleetID, Region: "local", Capacity: 1,
		})
		require.NoError(t, err)
		assert.NoError(t, mgr.Deallocate(ctx, alloc.ID))
	})
	t.Run("should_deallocate_the_old_allocation", func(t *testing.T) {
		assert.NoError(t, mgr.Deallocate(ctx, fleet.AllocationID(r.liveAllocID)))
	})
}
