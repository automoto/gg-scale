//go:build integration

// e2e:bucket b

package migrate_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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
