//go:build integration

// e2e:bucket b

package migrate_test

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/migrate"
)

// migrationsUpTo copies the migrations numbered up to last into a new
// directory: the migrations that an older release bundles.
func migrationsUpTo(t *testing.T, last uint64) string {
	t.Helper()
	dir := t.TempDir()
	entries, err := os.ReadDir(migrationsDir(t))
	require.NoError(t, err)
	for _, e := range entries {
		num, err := strconv.ParseUint(strings.SplitN(e.Name(), "_", 2)[0], 10, 32)
		if err != nil || num > last {
			continue
		}
		data, err := os.ReadFile(filepath.Join(migrationsDir(t), e.Name()))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, e.Name()), data, 0o600))
	}
	return dir
}

// A release before the sealed server_secrets column reads a cleared value as
// no key, so it must refuse to start against the migrated schema.
func TestUp_should_refuse_a_release_that_does_not_bundle_the_sealed_server_secrets(t *testing.T) {
	// Arrange
	dsn := startPostgres(t)
	r, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	require.NoError(t, r.Up())
	require.NoError(t, r.Close())
	old, err := migrate.New(dsn, migrationsUpTo(t, 92))
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	// Act
	err = old.Up()

	// Assert
	assert.ErrorContains(t, err, "bundles migration 93 or later")
}

// The startup conversion lists the projects and fleets of all tenants through
// a function that runs as the role of the migrations. Without BYPASSRLS that
// role sees no row, so the sealed column must not be added for it.
func TestUp_should_refuse_a_migration_role_that_row_level_security_hides_rows_from(t *testing.T) {
	// Arrange: the schema at 92, then a role with no bypass runs the rest.
	ctx := context.Background()
	dsn := startPostgres(t)
	r, err := migrate.New(dsn, migrationsUpTo(t, 92))
	require.NoError(t, err)
	require.NoError(t, r.Up())
	require.NoError(t, r.Close())
	owner, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Close(ctx) })
	_, err = owner.Exec(ctx, `
		CREATE ROLE no_bypass_migrator LOGIN PASSWORD 'pw' NOSUPERUSER NOBYPASSRLS;
		GRANT CREATE ON SCHEMA public TO no_bypass_migrator;
		GRANT ALL ON TABLE schema_migrations, schema_compat TO no_bypass_migrator;`)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.User = url.UserPassword("no_bypass_migrator", "pw")
	limited, err := migrate.New(u.String(), migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = limited.Close() })

	// Act
	err = limited.Up()

	// Assert
	require.ErrorContains(t, err, "ALTER ROLE no_bypass_migrator BYPASSRLS")
	var hasColumn bool
	var floor int
	require.NoError(t, owner.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'server_secrets' AND column_name = 'value_enc')`).Scan(&hasColumn))
	require.NoError(t, owner.QueryRow(ctx, `SELECT min_bundled_version FROM schema_compat`).Scan(&floor))
	// golang-migrate marks the version dirty before it runs a file, so the
	// recovery after the ALTER ROLE is "migrate force 92", as the text says.
	var version int
	var dirty bool
	require.NoError(t, owner.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty))
	assert.Equal(t, []any{false, 0, 93, true}, []any{hasColumn, floor, version, dirty})
}

// The stored CSRF secrets of control panel sessions are replaced with new
// random values: the token is computed from the session row, and a host of
// the previous release that still runs keeps a non-empty secret to compare.
func TestUp_should_replace_the_stored_csrf_secrets_of_control_panel_sessions(t *testing.T) {
	// Arrange
	ctx := context.Background()
	dsn := startPostgres(t)
	r, err := migrate.New(dsn, migrationsUpTo(t, 94))
	require.NoError(t, err)
	require.NoError(t, r.Up())
	require.NoError(t, r.Close())
	owner, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Close(ctx) })
	_, err = owner.Exec(ctx, `
		INSERT INTO control_panel_users (id, email, password_hash) VALUES (1, 'u@example.com', 'x');
		INSERT INTO control_panel_sessions (control_panel_user_id, refresh_hash, csrf_secret, expires_at)
		VALUES (1, 'a', 'secret-a', now() + interval '1 hour'), (1, 'b', 'secret-b', now() + interval '1 hour');`)
	require.NoError(t, err)
	all, err := migrate.New(dsn, migrationsDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = all.Close() })

	// Act
	require.NoError(t, all.Up())

	// Assert
	var replaced, distinct int
	var nullable string
	require.NoError(t, owner.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE length(csrf_secret) >= 32 AND csrf_secret NOT IN ('secret-a', 'secret-b')),
		       count(DISTINCT csrf_secret)
		FROM control_panel_sessions`).Scan(&replaced, &distinct))
	require.NoError(t, owner.QueryRow(ctx,
		`SELECT is_nullable FROM information_schema.columns WHERE table_name = 'control_panel_sessions' AND column_name = 'csrf_secret'`).Scan(&nullable))
	assert.Equal(t, []any{2, 2, "NO"}, []any{replaced, distinct, nullable})
}
