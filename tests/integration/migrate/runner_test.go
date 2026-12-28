//go:build integration

// e2e:bucket b

package migrate_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/automoto/gg-scale/internal/migrate"
)

func startPostgres(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx,
		"postgres:17",
		tcpostgres.WithDatabase("ggscale_test"),
		tcpostgres.WithUsername("ggscale"),
		tcpostgres.WithPassword("ggscale"),
		tcpostgres.BasicWaitStrategies(),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = ctr.Terminate(shutdownCtx)
	})

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	return dsn
}

func migrationsDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "..", "db", "migrations"))
	require.NoError(t, err)
	return abs
}

// latestMigrationVersion returns the highest migration number in the directory
// (e.g. 12 for 0012_*.up.sql), so version assertions track new migrations
// instead of hardcoding a number that goes stale.
func latestMigrationVersion(t *testing.T) uint {
	t.Helper()
	entries, err := os.ReadDir(migrationsDir(t))
	require.NoError(t, err)
	var latest uint
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		num, err := strconv.ParseUint(strings.SplitN(name, "_", 2)[0], 10, 32)
		require.NoError(t, err, "migration filename %q must start with a number", name)
		if uint(num) > latest {
			latest = uint(num)
		}
	}
	require.NotZero(t, latest, "no migrations found")
	return latest
}

func openDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func extensionCount(t *testing.T, dsn string) int {
	t.Helper()
	db := openDB(t, dsn)

	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM pg_extension WHERE extname IN ('pgcrypto','citext')`).Scan(&n)
	require.NoError(t, err)
	return n
}

func tableExists(t *testing.T, dsn, name string) bool {
	t.Helper()
	db := openDB(t, dsn)

	var exists bool
	err := db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = $1
		)`, name).Scan(&exists)
	require.NoError(t, err)
	return exists
}

func policyCount(t *testing.T, dsn, table string) int {
	t.Helper()
	db := openDB(t, dsn)

	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM pg_policies WHERE schemaname = 'public' AND tablename = $1`, table).Scan(&n)
	require.NoError(t, err)
	return n
}

func TestUp_applies_all_pending_migrations(t *testing.T) {
	dsn := startPostgres(t)

	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	require.NoError(t, r.Up())

	assert.Equal(t, 2, extensionCount(t, dsn))
}

func TestDown_reverses_last_migration(t *testing.T) {
	dsn := startPostgres(t)

	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	require.NoError(t, r.Up())
	require.NoError(t, r.Down())

	assert.Equal(t, 0, extensionCount(t, dsn))
}

func TestVersion_reports_current_schema_version(t *testing.T) {
	dsn := startPostgres(t)

	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	require.NoError(t, r.Up())

	v, dirty, err := r.Version()
	require.NoError(t, err)
	assert.Equal(t, latestMigrationVersion(t), v)
	assert.False(t, dirty)
}

func TestForce_clears_dirty_flag_and_sets_version(t *testing.T) {
	dsn := startPostgres(t)

	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	require.NoError(t, r.Up())

	// The last good version is whatever Up() just reached; capturing it keeps
	// this test correct as new migrations are added. Re-running some migrations
	// (e.g. the destructive tier rename) is not idempotent, so force back to the
	// fully-applied version rather than an earlier one.
	lastGood, _, err := r.Version()
	require.NoError(t, err)

	// Simulate a failed migration that left the schema marked dirty:
	// golang-migrate then refuses every Up/Down until the flag is cleared.
	db := openDB(t, dsn)
	_, err = db.Exec(`UPDATE schema_migrations SET dirty = true`)
	require.NoError(t, err)
	_, dirty, err := r.Version()
	require.NoError(t, err)
	require.True(t, dirty, "precondition: schema should read dirty")

	// Forcing to the last good version clears the dirty flag without
	// running any migration SQL.
	require.NoError(t, r.Force(int(lastGood)))

	v, dirty, err := r.Version()
	require.NoError(t, err)
	assert.Equal(t, lastGood, v)
	assert.False(t, dirty, "force must clear the dirty flag")

	// And migrations run again afterwards (no-op here, but must not error).
	assert.NoError(t, r.Up())
}

// The index build of the first server waits for each older snapshot. A second
// server that waits for the migration lock inside a statement holds one.
func TestUp_two_servers_at_the_same_time_should_both_start(t *testing.T) {
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0072")
	db := openDB(t, dsn)
	servers := make(chan error, 2)
	endWrite := startDuringAWrite(t, dsn, db, servers)
	go func() { servers <- migrateAll(dsn, migrationsDir(t)) }()
	time.Sleep(2 * time.Second) // The second server waits for the lock now.
	endWrite()

	assert.NoError(t, errors.Join(<-servers, <-servers))
}

// A release that does not know our lock waits for the lock of golang-migrate
// inside a statement, for example when a server of it starts again.
func TestUp_should_finish_when_a_server_of_an_old_release_starts(t *testing.T) {
	ctx := context.Background()
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0072")
	db := openDB(t, dsn)
	servers := make(chan error, 1)
	endWrite := startDuringAWrite(t, dsn, db, servers)
	lockID, err := database.GenerateAdvisoryLockId("/ggscale_test", "public", "schema_migrations")
	require.NoError(t, err)
	oldRelease := make(chan error, 1)
	go func() {
		conn, err := db.Conn(ctx)
		if err == nil {
			_, err = conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lockID)
			err = errors.Join(err, conn.Raw(func(any) error { return driver.ErrBadConn }), conn.Close())
		}
		oldRelease <- err
	}()
	time.Sleep(2 * time.Second) // The old release waits, if the lock is taken.
	endWrite()

	assert.NoError(t, <-servers)
	<-oldRelease
	version, dirty := schemaVersion(t, db)
	assert.Equal(t, latestMigrationVersion(t), version)
	assert.False(t, dirty)
}

// An earlier release stored a name of any length at the website sign-up.
func TestUp_should_accept_a_very_long_display_name(t *testing.T) {
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0077")
	db := openDB(t, dsn)
	_, err := db.Exec(`
		INSERT INTO player_accounts (email, password_hash, display_name)
		SELECT 'long@example.com', 'x', string_agg(md5(n::text), '') FROM generate_series(1, 400) n`)
	require.NoError(t, err)

	require.NoError(t, migrateAll(dsn, migrationsDir(t)))

	var valid bool
	require.NoError(t, db.QueryRow(`SELECT indisvalid FROM pg_index WHERE indexrelid = 'player_accounts_display_name_idx'::regclass`).Scan(&valid))
	assert.True(t, valid)
}

// An accept and a block at the same moment could leave both edges.
func TestUp_should_end_a_friendship_beside_a_block(t *testing.T) {
	dsn := startPostgres(t)
	migrateBefore(t, dsn, "0080")
	db := openDB(t, dsn)
	_, err := db.Exec(`
		INSERT INTO player_accounts (id, email, password_hash)
		SELECT lpad(n::text, 32, '0')::uuid, n || '@example.com', 'x' FROM generate_series(1, 6) n`)
	require.NoError(t, err)
	_, err = db.Exec(`
		INSERT INTO friend_edges (from_account_id, to_account_id, status)
		SELECT lpad(a::text, 32, '0')::uuid, lpad(b::text, 32, '0')::uuid, status
		FROM (VALUES
			(1, 2, 'accepted'), (2, 1, 'blocked'),
			(3, 4, 'blocked'), (4, 3, 'blocked'),
			(5, 6, 'accepted')) edge (a, b, status)`)
	require.NoError(t, err)

	require.NoError(t, migrateAll(dsn, migrationsDir(t)))

	var left string
	require.NoError(t, db.QueryRow(`
		SELECT string_agg(right(from_account_id::text, 1) || '-' || right(to_account_id::text, 1) || ' ' || status, ', ' ORDER BY from_account_id)
		FROM friend_edges`).Scan(&left))
	assert.Equal(t, "2-1 blocked, 3-4 blocked, 4-3 blocked, 5-6 accepted", left)
}

func migrateAll(dsn, dir string) error {
	r, err := migrate.New(dsn, dir)
	if err != nil {
		return err
	}
	return errors.Join(r.Up(), r.Close())
}

// migrateBefore applies the migrations below the given number.
func migrateBefore(t *testing.T, dsn, number string) {
	t.Helper()
	dir := t.TempDir()
	files, err := filepath.Glob(filepath.Join(migrationsDir(t), "*.sql"))
	require.NoError(t, err)
	for _, f := range files {
		if filepath.Base(f) < number {
			require.NoError(t, os.Symlink(f, filepath.Join(dir, filepath.Base(f))))
		}
	}
	require.NoError(t, migrateAll(dsn, dir))
}

// startDuringAWrite starts a server while a write to storage_objects is open,
// and returns when its index build waits for that write.
func startDuringAWrite(t *testing.T, dsn string, db *sql.DB, result chan<- error) (endWrite func()) {
	t.Helper()
	write, err := db.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	_, err = write.Exec(`LOCK TABLE storage_objects IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	dir := migrationsDir(t)
	go func() { result <- migrateAll(dsn, dir) }()
	require.Eventually(t, func() bool {
		var n int
		err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%CONCURRENTLY%'`).Scan(&n)
		return err == nil && n == 1
	}, 30*time.Second, 10*time.Millisecond)
	return func() { require.NoError(t, write.Rollback()) }
}

func schemaVersion(t *testing.T, db *sql.DB) (version uint, dirty bool) {
	t.Helper()
	require.NoError(t, db.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty))
	return version, dirty
}

// A stopped CREATE INDEX CONCURRENTLY keeps an invalid index, and the next try
// with IF NOT EXISTS skips it.
func TestUp_should_warn_about_an_invalid_index(t *testing.T) {
	dsn := startPostgres(t)
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Up())
	db := openDB(t, dsn)
	_, err = db.Exec(`CREATE TABLE stopped_build (n INT)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO stopped_build VALUES (1), (1)`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE UNIQUE INDEX CONCURRENTLY stopped_build_idx ON stopped_build (n)`)
	require.Error(t, err)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	require.NoError(t, r.Up())

	assert.Contains(t, logs.String(), "stopped_build_idx")
}

func TestUp_creates_all_phase1_tables(t *testing.T) {
	dsn := startPostgres(t)

	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	require.NoError(t, r.Up())

	for _, table := range []string{
		"tenants", "projects", "api_keys",
		"project_players", "sessions",
		"storage_objects",
		"leaderboards", "leaderboard_entries",
		"friend_edges",
		"audit_log",
		"platform_audit_log",
		"usage_samples",
		"control_panel_users", "control_panel_memberships", "control_panel_sessions",
	} {
		assert.True(t, tableExists(t, dsn, table), "table %s should exist", table)
	}
}

func TestUp_enables_rls_with_isolation_policy(t *testing.T) {
	dsn := startPostgres(t)

	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	require.NoError(t, r.Up())

	for _, table := range []string{
		"tenants", "projects", "api_keys",
		"project_players", "sessions",
		"storage_objects",
		"leaderboards", "leaderboard_entries",
		"audit_log",
		"usage_samples",
	} {
		assert.GreaterOrEqual(t, policyCount(t, dsn, table), 1, "%s should have an RLS policy", table)
	}
	// friend_edges was reworked in migration 0058 to reference GLOBAL
	// player_accounts; like player_accounts it is platform-wide and
	// deliberately carries NO tenant RLS policy.
	assert.Equal(t, 0, policyCount(t, dsn, "friend_edges"), "friend_edges is global — no RLS policy")
	assert.Equal(t, 0, policyCount(t, dsn, "player_accounts"), "player_accounts is global — no RLS policy")
}

func TestDown_tears_down_the_baseline(t *testing.T) {
	dsn := startPostgres(t)

	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	require.NoError(t, r.Up())
	require.NoError(t, r.Down())

	v, dirty, err := r.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(0), v)
	assert.False(t, dirty)
	assert.False(t, tableExists(t, dsn, "tenants"))
}

func TestUp_creates_monthly_partitions_for_usage_samples(t *testing.T) {
	dsn := startPostgres(t)

	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	require.NoError(t, r.Up())

	db := openDB(t, dsn)
	var n int
	err = db.QueryRow(`
		SELECT COUNT(*) FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhparent
		WHERE c.relname = 'usage_samples'`).Scan(&n)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 12, "should auto-create at least 12 monthly partitions")
}

func TestUp_refuses_a_release_below_the_schema_compat_floor(t *testing.T) {
	dsn := startPostgres(t)
	// The pgx5 scheme and an x- param are valid migrate URLs that pgx itself
	// cannot use.
	migrateDSN := strings.Replace(dsn, "postgres://", "pgx5://", 1) + "&x-migrations-table=schema_migrations"
	r, err := migrate.New(migrateDSN, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Up())
	latest := latestMigrationVersion(t)
	// A later release applied one more migration and raised the floor past
	// this one.
	require.NoError(t, r.Force(int(latest)+1))
	db := openDB(t, dsn)
	_, err = db.Exec(`UPDATE schema_compat SET min_bundled_version = $1`, latest+1)
	require.NoError(t, err)

	assert.ErrorContains(t, r.Up(), "deploy a newer release")

	_, err = db.Exec(`UPDATE schema_compat SET min_bundled_version = $1`, latest)
	require.NoError(t, err)
	assert.NoError(t, r.Up())
}
