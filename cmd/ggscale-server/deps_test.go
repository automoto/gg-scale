package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Agones backend runs in the plugin binary ggscale-fleet-agones. The
// server binary must not link it or the Agones client.
func TestServer_should_not_link_the_agones_backend(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	require.NoError(t, err, "go list: %s", out)

	var linked []string
	for _, pkg := range strings.Fields(string(out)) {
		if strings.HasPrefix(pkg, "agones.dev/agones") || pkg == "github.com/automoto/gg-scale/internal/fleet/agones" {
			linked = append(linked, pkg)
		}
	}

	assert.Empty(t, linked)
}
