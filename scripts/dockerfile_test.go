package scripts

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
)

func serverDockerfile(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(repoPath(t, "Dockerfile"))
	require.NoError(t, err)
	return string(data)
}

// dockerfileRun returns the RUN instruction that contains want, with its
// continuation lines joined.
func dockerfileRun(t *testing.T, want string) string {
	t.Helper()
	text := strings.ReplaceAll(serverDockerfile(t), "\\\n", " ")
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "RUN ") && strings.Contains(line, want) {
			return line
		}
	}
	return ""
}

func defaultPluginDir(t *testing.T) string {
	t.Helper()
	field, ok := reflect.TypeFor[config.Config]().FieldByName("FleetPluginDir")
	require.True(t, ok)
	return field.Tag.Get("envDefault")
}

func TestDockerfile_should_build_the_agones_plugin_like_the_server(t *testing.T) {
	run := dockerfileRun(t, "./cmd/ggscale-fleet-agones")

	for _, want := range []string{"CGO_ENABLED=0", "GOOS=$TARGETOS", "GOARCH=$TARGETARCH", `-ldflags="-s -w`} {
		t.Run(want, func(t *testing.T) {
			assert.Contains(t, run, want)
		})
	}
}

func TestDockerfile_should_copy_the_plugins_to_the_default_plugin_dir(t *testing.T) {
	assert.Contains(t, serverDockerfile(t), "/out/plugins/ "+defaultPluginDir(t)+"/")
}

func TestDockerfile_should_write_the_sha256_of_the_plugin_in_its_manifest(t *testing.T) {
	run := dockerfileRun(t, "ggscale-fleet-agones.manifest.toml")

	assert.Contains(t, run, "sha256sum /out/plugins/ggscale-fleet-agones")
}

func TestDockerfile_should_not_let_the_group_or_others_write_the_plugins(t *testing.T) {
	run := dockerfileRun(t, "chmod")

	assert.Equal(t, []bool{true, true, true}, []bool{
		strings.Contains(run, "chmod 0755 /out/plugins /out/plugins/ggscale-fleet-agones"),
		strings.Contains(run, "chmod 0644 /out/plugins/ggscale-fleet-agones.manifest.toml"),
		!strings.Contains(run, "777"),
	})
}

// The plugin has no commit or release variable, so -X flags would do nothing.
func TestDockerfile_should_not_set_variables_that_the_plugin_does_not_have(t *testing.T) {
	run := dockerfileRun(t, "./cmd/ggscale-fleet-agones")

	assert.NotContains(t, run, "-X main.")
}
