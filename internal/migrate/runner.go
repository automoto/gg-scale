// Package migrate is a thin wrapper around golang-migrate/migrate so the
// command and tests share one entry point. Migrations live in db/migrations/
// and are forward-only (expand-and-contract for column changes).
package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5"
)

// Runner applies golang-migrate migrations against a Postgres database.
type Runner struct {
	m   *migrate.Migrate
	src source.Driver
	// minBundled reads schema_compat.min_bundled_version. A field so the stub
	// tests can set it.
	minBundled func() (uint, error)
	// invalidIndexes lists the indexes that Postgres does not use. A field so
	// the stub tests can set it.
	invalidIndexes func() ([]string, error)
	// lock waits until no other server migrates. A field so the stub tests can
	// set it.
	lock func() (unlock func(), err error)
	// raiseFloor raises schema_compat.min_bundled_version and reports whether
	// it went up. A field so the stub tests can set it.
	raiseFloor func(version uint) (bool, error)
}

// FleetConnectionsFloor is the newest migration that a server needs to handle
// fleets on project connections. An earlier release ignores
// fleets.connection_id and would start such a fleet on the platform default
// backend. The server raises the floor to it when FLEET_PROJECT_PLUGINS is set.
const FleetConnectionsFloor = 101

// New constructs a Runner reading SQL migrations from migrationsDir and
// applying them to databaseURL (a postgres:// connection string).
func New(databaseURL, migrationsDir string) (*Runner, error) {
	dsn, err := pgxDSN(databaseURL)
	if err != nil {
		return nil, err
	}
	src, err := source.Open("file://" + migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("open migrations: %w", err)
	}
	unlock, err := lockMigrations(databaseURL)
	if err != nil {
		_ = src.Close()
		return nil, fmt.Errorf("migration lock: %w", err)
	}
	defer unlock()
	drv, err := database.Open(dsn)
	if err != nil {
		_ = src.Close()
		return nil, fmt.Errorf("init migrate: %w", err)
	}
	m, err := migrate.NewWithInstance("file", src, "pgx5", noLibraryLock{drv})
	if err != nil {
		_ = drv.Close()
		_ = src.Close()
		return nil, fmt.Errorf("init migrate: %w", err)
	}
	return &Runner{
		m: m, src: src,
		minBundled:     func() (uint, error) { return readMinBundled(databaseURL) },
		invalidIndexes: func() ([]string, error) { return readInvalidIndexes(databaseURL) },
		lock:           func() (func(), error) { return lockMigrations(databaseURL) },
		raiseFloor:     func(v uint) (bool, error) { return raiseMinBundled(databaseURL, v) },
	}, nil
}

// noLibraryLock turns off the lock of golang-migrate. Releases before
// lockMigrations wait for it inside a statement, and so does each start after a
// server was killed during an index build. See lockMigrations for the deadlock.
type noLibraryLock struct{ database.Driver }

func (noLibraryLock) Lock() error   { return nil }
func (noLibraryLock) Unlock() error { return nil }

// Up applies all pending migrations. ErrNoChange is treated as success. A clean
// database already past the newest bundled migration is also a no-op: an older
// release must start against a schema a newer release expanded (rollback),
// unless a later contract migration raised schema_compat above this release.
func (r *Runner) Up() error {
	unlock, err := r.lock()
	if err != nil {
		return fmt.Errorf("migration lock: %w", err)
	}
	defer unlock()
	v, dirty, err := r.Version()
	if err != nil {
		return err
	}
	newest, err := newestVersion(r.src)
	if err != nil {
		return err
	}
	// newest == 0 means an empty migrations dir (a bad image or mount): fail
	// in m.Up() as before rather than start against an unknown schema.
	if !dirty && newest > 0 && v > newest {
		floor, err := r.minBundled()
		if err != nil {
			return fmt.Errorf("read schema_compat: %w", err)
		}
		if newest < floor {
			return fmt.Errorf("the database needs a release that bundles migration %d or later; this release stops at %d, so a later release dropped schema it uses: deploy a newer release", floor, newest)
		}
		slog.Warn("database schema is newer than this release's migrations; skipping migrate",
			"db_version", v, "newest_bundled_version", newest)
		return nil
	}
	if err := r.m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	r.warnInvalidIndexes()
	return nil
}

// warnInvalidIndexes reports an index that a stopped CREATE INDEX CONCURRENTLY
// left. The next Up() skips it (IF NOT EXISTS), so queries run without it. It
// is no error: a REINDEX CONCURRENTLY of the operator also shows one.
func (r *Runner) warnInvalidIndexes() {
	names, err := r.invalidIndexes()
	if err != nil {
		slog.Warn("migrate: could not look for invalid indexes", "err", err)
		return
	}
	if len(names) > 0 {
		slog.Warn("the database has invalid indexes that no query uses; run REINDEX INDEX CONCURRENTLY for each one", "indexes", names)
	}
}

// Down reverses the most recently applied migration.
func (r *Runner) Down() error {
	unlock, err := r.lock()
	if err != nil {
		return fmt.Errorf("migration lock: %w", err)
	}
	defer unlock()
	if err := r.m.Down(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}

// Force sets the recorded migration version and clears the dirty flag without
// running any migration SQL. It exists to recover from a failed migration: when
// an Up() aborts mid-way, golang-migrate marks the version dirty and then
// refuses every subsequent Up/Down. Point the version at the last
// successfully-applied migration, then redeploy so Up() re-runs the fixed one.
// Forcing does NOT undo schema changes; this only repairs the bookkeeping. A
// failed migration has already rolled itself back, with one exception: a stopped
// CREATE INDEX CONCURRENTLY leaves an invalid index. Drop it before the redeploy.
func (r *Runner) Force(version int) error {
	unlock, err := r.lock()
	if err != nil {
		return fmt.Errorf("migration lock: %w", err)
	}
	defer unlock()
	return r.m.Force(version)
}

// RaiseFloor raises the release floor to version, so a release that bundles
// fewer migrations refuses to start against the database. It never lowers
// the floor. A feature switch calls it before the server writes data that an
// earlier release would handle wrongly.
func (r *Runner) RaiseFloor(version uint) error {
	unlock, err := r.lock()
	if err != nil {
		return fmt.Errorf("migration lock: %w", err)
	}
	defer unlock()
	raised, err := r.raiseFloor(version)
	if err != nil {
		return fmt.Errorf("raise schema_compat: %w", err)
	}
	if raised {
		slog.Info("release floor raised: a release that bundles fewer migrations no longer starts against this database",
			"min_bundled_version", version)
	}
	return nil
}

// Version returns the current schema version and whether the schema is dirty.
// A pristine database returns (0, false, nil).
func (r *Runner) Version() (uint, bool, error) {
	v, dirty, err := r.m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return 0, false, nil
	}
	return v, dirty, err
}

// Close releases the migration runner's database and source handles.
// Returns the joined source + database close errors, if any.
func (r *Runner) Close() error {
	if r.m == nil {
		return nil
	}
	srcErr, dbErr := r.m.Close()
	return errors.Join(srcErr, dbErr)
}

// readMinBundled returns the lowest newest-bundled migration a release needs to
// start against the database at databaseURL.
func readMinBundled(databaseURL string) (uint, error) {
	var v uint
	err := withConn(databaseURL, func(ctx context.Context, conn *pgx.Conn) error {
		return conn.QueryRow(ctx, `SELECT min_bundled_version FROM schema_compat`).Scan(&v)
	})
	return v, err
}

// raiseMinBundled sets min_bundled_version to version when it is lower, and
// reports whether it did.
func raiseMinBundled(databaseURL string, version uint) (bool, error) {
	var raised bool
	err := withConn(databaseURL, func(ctx context.Context, conn *pgx.Conn) error {
		tag, err := conn.Exec(ctx, `UPDATE schema_compat SET min_bundled_version = $1 WHERE min_bundled_version < $1`, int64(version))
		raised = tag.RowsAffected() > 0
		return err
	})
	return raised, err
}

// readInvalidIndexes returns the names of the invalid indexes.
func readInvalidIndexes(databaseURL string) ([]string, error) {
	var names []string
	err := withConn(databaseURL, func(ctx context.Context, conn *pgx.Conn) error {
		rows, err := conn.Query(ctx, `SELECT indexrelid::regclass::text FROM pg_index WHERE NOT indisvalid ORDER BY 1`)
		if err != nil {
			return err
		}
		names, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	return names, err
}

// lockMigrations waits until no other server holds the lock. golang-migrate has
// a lock too, but waits for it inside a statement. That statement holds a
// snapshot, CREATE INDEX CONCURRENTLY of the other server waits for the
// snapshot, and Postgres ends one of the two with a deadlock error. So this lock
// replaces it, see noLibraryLock.
func lockMigrations(databaseURL string) (unlock func(), err error) {
	ctx := context.Background()
	conn, err := connect(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	unlock = func() { _ = conn.Close(ctx) }
	for tries := 0; ; tries++ {
		var locked bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('ggscale_migrate', 0))`).Scan(&locked); err != nil {
			unlock()
			return nil, err
		}
		if locked {
			return unlock, nil
		}
		if tries%120 == 0 { // each 30 seconds
			slog.Info("migrate: another server migrates the database; waiting")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// withConn runs fn on a connection of its own.
func withConn(databaseURL string, fn func(context.Context, *pgx.Conn) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := connect(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	return fn(ctx, conn)
}

func connect(ctx context.Context, databaseURL string) (*pgx.Conn, error) {
	// pgx cannot parse pgx5:// and sends x- params to Postgres, which refuses them.
	u, err := url.Parse(databaseURL)
	if err != nil {
		return nil, err
	}
	u = migrate.FilterCustomQuery(u)
	if u.Scheme == "pgx5" {
		u.Scheme = "postgres"
	}
	return pgx.Connect(ctx, u.String())
}

// newestVersion returns the highest migration version in src.
func newestVersion(src source.Driver) (uint, error) {
	v, err := src.First()
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read first migration: %w", err)
	}
	for {
		next, err := src.Next(v)
		if errors.Is(err, os.ErrNotExist) {
			return v, nil
		}
		if err != nil {
			return 0, fmt.Errorf("read migration after %d: %w", v, err)
		}
		v = next
	}
}

// pgxDSN ensures the DSN uses the pgx5 driver scheme that golang-migrate
// understands (`pgx5://...`). Both `postgres://` and `postgresql://` are
// accepted on input.
func pgxDSN(in string) (string, error) {
	if in == "" {
		return "", errors.New("empty database URL")
	}
	switch {
	case strings.HasPrefix(in, "postgres://"):
		return "pgx5://" + strings.TrimPrefix(in, "postgres://"), nil
	case strings.HasPrefix(in, "postgresql://"):
		return "pgx5://" + strings.TrimPrefix(in, "postgresql://"), nil
	default:
		return in, nil
	}
}
