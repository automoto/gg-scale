// Command ggscale-fleet-agones is the Agones fleet plugin. It allocates game
// servers from an Agones cluster.
//
// Put the built binary in FLEET_PLUGIN_DIR as ggscale-fleet-agones and run
// the server with FLEET_BACKEND=plugin:agones. The server passes the plugin
// its settings in the environment: AGONES_NAMESPACE, AGONES_KUBECONFIG,
// AGONES_PROJECT_ISOLATION and the K3S_* values.
package main

import (
	"fmt"
	"os"

	goplugin "github.com/hashicorp/go-plugin"

	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

func main() {
	s, err := loadSettings(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ggscale-fleet-agones:", err)
		os.Exit(1)
	}
	backend, err := newBackend(s)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ggscale-fleet-agones:", err)
		os.Exit(1)
	}
	// Both protocol versions: the backend does not serve a project
	// connection yet, so the plugin side refuses a request with one.
	goplugin.Serve(fleetplugin.ServeConfig(backend))
}
