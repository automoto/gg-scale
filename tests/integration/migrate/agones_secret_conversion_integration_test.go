//go:build integration

// e2e:bucket b

package migrate_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

// appRolePool opens a pool that runs as ggscale_app, as the server does, so
// row level security applies.
func appRolePool(t *testing.T, dsn string) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return db.NewPool(pool)
}

// configRecorder is a fleet backend that keeps the config of each
// allocation.
type configRecorder struct {
	name string
	got  []map[string]string
}

func (b *configRecorder) Name() string { return b.name }

func (b *configRecorder) Allocate(_ context.Context, _ *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	b.got = append(b.got, req.Config)
	return &fleet.Allocation{BackendRef: "ref-1", Address: "127.0.0.1:7777", Status: fleet.StatusReady}, nil
}

func (*configRecorder) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	return nil
}

func (*configRecorder) Status(context.Context, *fleet.Connection, fleet.AllocationID, string) (fleet.Status, error) {
	return fleet.StatusAllocated, nil
}

func (*configRecorder) Watch(context.Context, *fleet.Connection, fleet.AllocationID, string) (<-chan fleet.StatusUpdate, error) {
	return nil, fleet.ErrUnsupported
}

func (*configRecorder) HealthCheck(context.Context, *fleet.Connection) error { return nil }

// conversionRows are the fleets of a database of the release before secret
// encryption, after all migrations and the start conversion.
type conversionRows struct {
	tenantID, projectID int64
	plainID             int64
	legacyTypedID       int64
	dataTypedID         int64
	pluginID            int64
	before              map[int64]string
	pool                *db.Pool
	cred                *secretseal.Cipher
	loadErr             error
}

const agonesPlainConfig = `{"namespace": "default", "fleet_name": "doomerang"}`

func insertFleet(t *testing.T, conn *sql.DB, tenantID, projectID int64, backend, config string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, conn.QueryRow(`
		INSERT INTO fleets (tenant_id, project_id, name, backend, config)
		VALUES ($1, $2, 'f' || gen_random_uuid(), $3, $4::jsonb) RETURNING id`,
		tenantID, projectID, backend, config).Scan(&id))
	return id
}

func storedConfig(t *testing.T, conn *sql.DB, id int64) string {
	t.Helper()
	var s string
	require.NoError(t, conn.QueryRow(`SELECT config::text FROM fleets WHERE id = $1`, id).Scan(&s))
	return s
}

// startAfterSecretConversion follows the start order of the server: the
// database is at the schema before secret encryption with Agones fleets of
// that release, then all migrations run, then secretconvert.Load runs with a
// root key and with the skip setting off.
func startAfterSecretConversion(t *testing.T) (*sql.DB, conversionRows) {
	t.Helper()
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0093")
	conn := openDB(t, dsn)
	var r conversionRows
	r.tenantID, r.projectID = insertTenant(t, conn, "agones")
	r.plainID = insertFleet(t, conn, r.tenantID, r.projectID, "agones", agonesPlainConfig)
	r.legacyTypedID = insertFleet(t, conn, r.tenantID, r.projectID, "agones", `{"fleet_name": "ggseal1:x"}`)
	r.dataTypedID = insertFleet(t, conn, r.tenantID, r.projectID, "agones", `{"fleet_name": "ggseal2:x"}`)
	r.pluginID = insertFleet(t, conn, r.tenantID, r.projectID, "plugin:demo", `{"api_token": "tok-demo"}`)
	r.before = map[int64]string{}
	for _, id := range []int64{r.plainID, r.legacyTypedID, r.dataTypedID} {
		r.before[id] = storedConfig(t, conn, id)
	}

	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	r.pool = appRolePool(t, dsn)
	root, err := secretseal.NewCipherKeyring(bytes.Repeat([]byte{0x11}, 32))
	require.NoError(t, err)
	store, err := secretseal.OpenStore(context.Background(), r.pool, root)
	require.NoError(t, err)
	_, r.cred, r.loadErr = secretconvert.Load(context.Background(), r.pool, store,
		secretconvert.Settings{BatchSize: 50}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return conn, r
}

func (r conversionRows) allocate(t *testing.T, backend *configRecorder, fleetID int64) error {
	t.Helper()
	mgr := fleet.NewManager(fleet.NewPostgresStore(r.pool), fleet.NewPostgresFleetStore(r.pool, r.cred), backend,
		fleet.ManagerOptions{Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{}})
	_, err := mgr.Allocate(db.WithTenant(context.Background(), r.tenantID), fleet.AllocationRequest{
		TenantID: r.tenantID, ProjectID: r.projectID, FleetID: fleetID, Region: "local", Capacity: 1,
	})
	return err
}

func TestAgonesPluginMigration_should_keep_the_agones_config_plain_through_the_secret_conversion(t *testing.T) {
	// Arrange and act
	conn, r := startAfterSecretConversion(t)

	// Assert
	t.Run("should_start_with_no_rows_that_do_not_convert", func(t *testing.T) {
		assert.NoError(t, r.loadErr)
	})
	t.Run("should_keep_each_agones_config_byte_for_byte", func(t *testing.T) {
		assert.Equal(t, r.before, map[int64]string{
			r.plainID:       storedConfig(t, conn, r.plainID),
			r.legacyTypedID: storedConfig(t, conn, r.legacyTypedID),
			r.dataTypedID:   storedConfig(t, conn, r.dataTypedID),
		})
	})
	t.Run("should_give_the_plugin_the_plain_values", func(t *testing.T) {
		backend := &configRecorder{name: fleet.AgonesBackend}
		err := r.allocate(t, backend, r.plainID)
		require.NoError(t, err)
		var want map[string]string
		require.NoError(t, json.Unmarshal([]byte(agonesPlainConfig), &want))
		assert.Equal(t, []map[string]string{want}, backend.got)
	})
	t.Run("should_refuse_an_agones_value_that_looks_sealed_and_send_nothing", func(t *testing.T) {
		backend := &configRecorder{name: fleet.AgonesBackend}
		errs := []bool{
			errors.Is(r.allocate(t, backend, r.legacyTypedID), fleet.ErrConfigNotOpened),
			errors.Is(r.allocate(t, backend, r.dataTypedID), fleet.ErrConfigNotOpened),
		}
		assert.Equal(t, []any{[]bool{true, true}, 0}, []any{errs, len(backend.got)})
	})
	t.Run("should_seal_the_config_of_another_plugin", func(t *testing.T) {
		stored := storedConfig(t, conn, r.pluginID)
		backend := &configRecorder{name: "plugin:demo"}
		require.NoError(t, r.allocate(t, backend, r.pluginID))
		assert.Equal(t, []any{true, []map[string]string{{"api_token": "tok-demo"}}},
			[]any{strings.Contains(stored, `"ggseal2:`), backend.got})
	})
}

// functionState is the owner and the settings of secret_conversion_tenants
// that do not come from its body.
func functionState(t *testing.T, conn *sql.DB) []string {
	t.Helper()
	var owner, secdef, volatile, config, acl string
	require.NoError(t, conn.QueryRow(`
		SELECT proowner::regrole::text, prosecdef::text, provolatile::text,
			coalesce(array_to_string(proconfig, ';'), ''), coalesce(array_to_string(proacl, ';'), '')
		FROM pg_proc WHERE oid = 'public.secret_conversion_tenants(bigint, integer)'::regprocedure`).
		Scan(&owner, &secdef, &volatile, &config, &acl))
	return []string{owner, secdef, volatile, config, acl}
}

func TestSecretConversionTenantsMigration_should_keep_the_owner_and_the_settings(t *testing.T) {
	// Arrange: another owner that bypasses row level security shows that the
	// migration does not give the function to the role that runs it.
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0098")
	conn := openDB(t, dsn)
	_, err := conn.Exec(`
		CREATE ROLE conversion_owner NOLOGIN BYPASSRLS;
		ALTER FUNCTION public.secret_conversion_tenants(bigint, integer) OWNER TO conversion_owner`)
	require.NoError(t, err)
	before := functionState(t, conn)

	// Act
	execMigrationFile(t, conn, "0098_secret_conversion_tenants_agones_plugin.up.sql")
	afterUp := functionState(t, conn)
	execMigrationFile(t, conn, "0098_secret_conversion_tenants_agones_plugin.down.sql")
	afterDown := functionState(t, conn)

	// Assert
	assert.Equal(t, [][]string{before, before}, [][]string{afterUp, afterDown})
}

func releaseFloor(t *testing.T, conn *sql.DB) int {
	t.Helper()
	var floor int
	require.NoError(t, conn.QueryRow(`SELECT min_bundled_version FROM schema_compat`).Scan(&floor))
	return floor
}

func TestUp_should_raise_the_release_floor_to_the_agones_conversion_rule_with_the_rename(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)

	// Act: the schema just after the rename of the Agones fleets.
	migrateBefore(t, dsn, "0097")

	// Assert
	assert.GreaterOrEqual(t, releaseFloor(t, openDB(t, dsn)), 98)
}

// A release with the secret conversion but without the Agones plugin rule
// seals the plain config of a plugin:agones fleet, so it must refuse to start
// against the migrated schema. The rename of the Agones fleets raises the
// floor.
func TestUp_should_refuse_a_release_without_the_agones_conversion_rule(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	old, err := migrate.New(dsn, migrationsUpTo(t, 95))
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	// Act
	err = old.Up()

	// Assert
	assert.ErrorContains(t, err, "this release stops at 95")
}

// The floor must hold from the rename on: at a clean version between the
// rename and the last migration of this release (after a recovery with
// migrate force, or a stop between two files) such a build must not start.
func TestUp_should_refuse_a_release_without_the_agones_conversion_rule_at_each_version_after_the_rename(t *testing.T) {
	for _, before := range []string{"0097", "0098"} {
		t.Run(before, func(t *testing.T) {
			// Arrange
			dsn := startPostgres(t)
			migrateBefore(t, dsn, before)
			old, err := migrate.New(dsn, migrationsUpTo(t, 95))
			require.NoError(t, err)
			t.Cleanup(func() { _ = old.Close() })

			// Act
			err = old.Up()

			// Assert
			assert.ErrorContains(t, err, "this release stops at 95")
		})
	}
}

func TestUp_should_migrate_this_release_from_each_version_before_the_rename(t *testing.T) {
	for _, before := range []string{"0093", "0096"} {
		t.Run(before, func(t *testing.T) {
			// Arrange
			dsn := startPostgres(t)
			migrateBefore(t, dsn, before)

			// Act
			err := migrateAll(dsn, migrationsDir(t))

			// Assert
			assert.NoError(t, err)
		})
	}
}

// The recovery in the header of the 0097 up file: after a stop in the
// middle, the version stays dirty at 97; migrate force 96, then start again.
func TestUp_should_recover_as_the_text_says_after_a_stop_in_the_allocation_rename(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0097")
	conn := openDB(t, dsn)
	_, err := conn.Exec(`UPDATE schema_migrations SET version = 97, dirty = true`)
	require.NoError(t, err)
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	// Act
	require.NoError(t, r.Force(96))
	err = r.Up()

	// Assert
	assert.NoError(t, err)
}

// The recovery in the header of the 0098 up file: a migration role that does
// not own secret_conversion_tenants cannot replace it.
func TestUp_should_recover_as_the_text_says_when_the_migration_role_does_not_own_the_function(t *testing.T) {
	// Arrange: the schema at 97, then another role with BYPASSRLS runs the rest.
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0098")
	conn := openDB(t, dsn)
	_, err := conn.Exec(`
		CREATE ROLE other_migrator LOGIN PASSWORD 'pw' NOSUPERUSER BYPASSRLS;
		GRANT CREATE ON SCHEMA public TO other_migrator;
		GRANT ALL ON TABLE schema_migrations, schema_compat TO other_migrator;`)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.User = url.UserPassword("other_migrator", "pw")
	// The files stop at 98: a later migration changes tables that this role
	// does not own, which is not what this test is about.
	limited, err := migrate.New(u.String(), migrationsUpTo(t, 98))
	require.NoError(t, err)
	t.Cleanup(func() { _ = limited.Close() })
	upErr := limited.Up()
	version, dirty := schemaVersion(t, conn)

	// Act: the steps of the text.
	_, err = conn.Exec(`ALTER FUNCTION public.secret_conversion_tenants(bigint, integer) OWNER TO other_migrator`)
	require.NoError(t, err)
	require.NoError(t, limited.Force(97))
	again := limited.Up()

	// Assert
	assert.Equal(t,
		[]any{true, uint(98), true, nil},
		[]any{upErr != nil && strings.Contains(upErr.Error(), "must be owner of function secret_conversion_tenants"), version, dirty, again})
}

func TestDown_should_keep_the_release_floor_of_the_agones_conversion_rule(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	require.NoError(t, migrateAll(dsn, migrationsDir(t)))
	conn := openDB(t, dsn)

	// Act
	execMigrationFile(t, conn, "0098_secret_conversion_tenants_agones_plugin.down.sql")
	execMigrationFile(t, conn, "0097_agones_plugin_allocations.down.sql")
	execMigrationFile(t, conn, "0096_agones_plugin_backend.down.sql")

	// Assert
	assert.GreaterOrEqual(t, releaseFloor(t, conn), 98)
}
