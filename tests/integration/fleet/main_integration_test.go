//go:build integration

package fleet_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/tests/integration/internal/pgtemplate"
)

// fleetPostgres is the one Postgres server of the package. Each test gets its
// own copy of the migrated template database.
var fleetPostgres = pgtemplate.New("ggscale_fleet")

// examplePlugin builds the example plugin once for the package. No test
// writes to its directory; each test keeps its call log in its own folder.
var examplePlugin struct {
	once sync.Once
	dir  string
	out  []byte
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	fleetPostgres.Close()
	if examplePlugin.dir != "" {
		_ = os.RemoveAll(examplePlugin.dir)
	}
	os.Exit(code)
}

// examplePluginDir returns the directory that holds the built example plugin.
func examplePluginDir(t *testing.T) string {
	t.Helper()
	examplePlugin.once.Do(func() {
		examplePlugin.dir, examplePlugin.err = os.MkdirTemp("", "ggscale-fleet-example-")
		if examplePlugin.err != nil {
			return
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(examplePlugin.dir, "ggscale-fleet-example"), "github.com/automoto/gg-scale/examples/ggscale-fleet-example")
		cmd.Env = os.Environ()
		examplePlugin.out, examplePlugin.err = cmd.CombinedOutput()
	})
	require.NoError(t, examplePlugin.err, "build example plugin: %s", examplePlugin.out)
	return examplePlugin.dir
}
