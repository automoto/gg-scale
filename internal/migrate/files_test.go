package migrate

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// migrationFile is the name form of a migration file: a version, a name, and
// up or down.
var migrationFile = regexp.MustCompile(`^(\d+)_[a-z0-9_]+\.(up|down)\.sql$`)

// bundledMigrations returns the up and down file names of each version in
// db/migrations.
func bundledMigrations(t *testing.T) map[int][]string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join("..", "..", "db", "migrations"))
	require.NoError(t, err)
	out := map[int][]string{}
	for _, e := range entries {
		m := migrationFile.FindStringSubmatch(e.Name())
		require.NotNil(t, m, "file %s does not have the name form of a migration", e.Name())
		version, err := strconv.Atoi(m[1])
		require.NoError(t, err)
		out[version] = append(out[version], m[2])
	}
	return out
}

// golang-migrate applies a lower version that arrives after a higher one
// never, and gives no error, so a gap or a missing file must fail here.
func TestMigrations_should_have_no_gap_in_their_numbers(t *testing.T) {
	// Arrange
	files := bundledMigrations(t)
	versions := make([]int, 0, len(files))
	for v := range files {
		versions = append(versions, v)
	}
	slices.Sort(versions)

	// Act
	var missing []int
	for v := versions[0]; v <= versions[len(versions)-1]; v++ {
		if _, ok := files[v]; !ok {
			missing = append(missing, v)
		}
	}

	// Assert
	assert.Empty(t, missing)
}

func TestMigrations_should_start_at_the_first_version(t *testing.T) {
	// Arrange
	files := bundledMigrations(t)

	// Act
	_, ok := files[1]

	// Assert
	assert.True(t, ok)
}

func TestMigrations_should_each_have_an_up_and_a_down_file(t *testing.T) {
	// Arrange
	files := bundledMigrations(t)

	// Act
	var incomplete []int
	for v, kinds := range files {
		slices.Sort(kinds)
		if !slices.Equal(kinds, []string{"down", "up"}) {
			incomplete = append(incomplete, v)
		}
	}

	// Assert
	assert.Empty(t, incomplete)
}
