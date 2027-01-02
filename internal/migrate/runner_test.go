package migrate

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/stub"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newStubRunner builds a Runner over two bundled migrations (versions 1 and 2)
// and a stub database already at dbVersion.
func newStubRunner(t *testing.T, dbVersion int, dirty bool) (*Runner, *stub.Stub) {
	t.Helper()
	return newStubRunnerWith(t, []string{"0001_a.up.sql", "0001_a.down.sql", "0002_b.up.sql", "0002_b.down.sql"}, dbVersion, dirty)
}

// newStubRunnerWith is newStubRunner over the given migration file names.
func newStubRunnerWith(t *testing.T, files []string, dbVersion int, dirty bool) (*Runner, *stub.Stub) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("SELECT 1;"), 0o600))
	}
	src, err := source.Open("file://" + dir)
	require.NoError(t, err)
	drv, err := stub.WithInstance(nil, &stub.Config{})
	require.NoError(t, err)
	db := drv.(*stub.Stub)
	require.NoError(t, db.SetVersion(dbVersion, dirty))
	m, err := migrate.NewWithInstance("file", src, "stub", db)
	require.NoError(t, err)
	r := &Runner{m: m, src: src, minBundled: func() (uint, error) { return 0, nil }, invalidIndexes: func() ([]string, error) { return nil, nil },
		lock: func() (func(), error) { return func() {}, nil }, raiseFloor: func(uint) (bool, error) { return true, nil }}
	t.Cleanup(func() { _ = r.Close() })
	return r, db
}

func TestUp_should_start_when_db_is_ahead_of_bundled_migrations(t *testing.T) {
	r, db := newStubRunner(t, 5, false)

	err := r.Up()

	assert.NoError(t, err)
	assert.Empty(t, db.MigrationSequence)
}

func TestUp_should_refuse_when_db_requires_a_newer_release(t *testing.T) {
	r, db := newStubRunner(t, 5, false)
	r.minBundled = func() (uint, error) { return 3, nil }

	err := r.Up()

	assert.ErrorContains(t, err, "migration 3 or later")
	assert.Empty(t, db.MigrationSequence)
}

func TestUp_should_start_when_release_meets_the_floor(t *testing.T) {
	r, _ := newStubRunner(t, 5, false)
	r.minBundled = func() (uint, error) { return 2, nil }

	assert.NoError(t, r.Up())
}

func TestUp_should_fail_when_db_is_ahead_and_dirty(t *testing.T) {
	r, _ := newStubRunner(t, 5, true)

	err := r.Up()

	var dirtyErr migrate.ErrDirty
	assert.True(t, errors.As(err, &dirtyErr), "got %v", err)
}

func TestUp_should_apply_pending_migrations_when_db_is_behind(t *testing.T) {
	r, db := newStubRunner(t, 1, false)

	require.NoError(t, r.Up())

	assert.Equal(t, 2, db.CurrentVersion)
}

func TestUp_should_fail_when_migrations_dir_is_empty(t *testing.T) {
	r, _ := newStubRunnerWith(t, nil, 5, false)

	assert.Error(t, r.Up())
}

func TestUp_should_fail_when_db_version_is_missing_below_newest(t *testing.T) {
	r, _ := newStubRunnerWith(t, []string{"0001_a.up.sql", "0002_b.up.sql", "0005_c.up.sql"}, 3, false)

	assert.Error(t, r.Up())
}

func TestRunner_should_wait_for_other_servers_before_each_change(t *testing.T) {
	for name, change := range map[string]func(*Runner) error{
		"up":          (*Runner).Up,
		"down":        (*Runner).Down,
		"force":       func(r *Runner) error { return r.Force(1) },
		"raise floor": func(r *Runner) error { return r.RaiseFloor(3) },
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := newStubRunner(t, 2, false)
			refused := errors.New("no lock")
			r.lock = func() (func(), error) { return nil, refused }

			assert.ErrorIs(t, change(r), refused)
		})
	}
}

func TestRaiseFloor_should_write_the_floor_while_it_holds_the_lock(t *testing.T) {
	r, _ := newStubRunner(t, 2, false)
	var steps []string
	r.lock = func() (func(), error) {
		steps = append(steps, "lock")
		return func() { steps = append(steps, "unlock") }, nil
	}
	r.raiseFloor = func(v uint) (bool, error) {
		steps = append(steps, "raise "+strconv.FormatUint(uint64(v), 10))
		return true, nil
	}

	require.NoError(t, r.RaiseFloor(101))

	assert.Equal(t, []string{"lock", "raise 101", "unlock"}, steps)
}

func TestRaiseFloor_should_return_the_error_of_the_write(t *testing.T) {
	r, _ := newStubRunner(t, 2, false)
	refused := errors.New("permission denied for table schema_compat")
	r.raiseFloor = func(uint) (bool, error) { return false, refused }

	assert.ErrorIs(t, r.RaiseFloor(101), refused)
}

func TestRaiseFloor_should_succeed_when_the_floor_is_already_higher(t *testing.T) {
	r, _ := newStubRunner(t, 2, false)
	r.raiseFloor = func(uint) (bool, error) { return false, nil }

	assert.NoError(t, r.RaiseFloor(101))
}
