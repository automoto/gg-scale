// Command ggscale-fleet-example is the reference fleet plugin: a noop backend
// that succeeds instantly with a hard-coded address. It doubles as the
// third-party plugin author template and as the integration-test fixture.
//
// Invoke: drop the built binary at $GGSCALE_PLUGIN_DIR/ggscale-fleet-example
// and run core with FLEET_BACKEND=plugin:example.
package main

import (
	"os"

	goplugin "github.com/hashicorp/go-plugin"

	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

func main() {
	backend := newNoopBackend(os.Getenv("GGSCALE_EXAMPLE_CALL_LOG"))
	backend.optionalSecret = os.Getenv("GGSCALE_EXAMPLE_OPTIONAL_FIELD") == "1"
	cfg := fleetplugin.ServeConfig(backend, protocolVersions(os.Getenv)...)
	if os.Getenv("GGSCALE_EXAMPLE_DROP_CONNECTION") == "1" {
		cfg.GRPCServer = droppingServer
	}
	goplugin.Serve(cfg)
}
