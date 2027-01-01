// Command ggscale-fleet-agones is the Agones fleet plugin. It allocates game
// servers from an Agones cluster: the platform cluster of the server, and
// the clusters of project connections.
//
// Put the built binary in FLEET_PLUGIN_DIR as ggscale-fleet-agones and run
// the server with FLEET_BACKEND=plugin:agones, or name it in
// FLEET_PROJECT_PLUGINS. The server passes the plugin its settings in the
// environment: AGONES_NAMESPACE, AGONES_KUBECONFIG, AGONES_PROJECT_ISOLATION
// and the K3S_* values for the platform cluster; GGSCALE_PLATFORM_DEFAULT,
// GGSCALE_PLUGIN_CLIENT_CACHE_SIZE and GGSCALE_PLUGIN_CLIENT_IDLE_TTL for
// project connections. The values of a project connection come only inside
// each request.
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/go-logr/logr"
	goplugin "github.com/hashicorp/go-plugin"
	"k8s.io/klog/v2"

	"github.com/automoto/gg-scale/internal/fleet/agones"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

func main() {
	silenceClientLogs()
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
	go sweepIdleClients(backend, s.ClientIdleTTL)
	// Both protocol versions: a host of version 1 never sends a connection,
	// and the plugin side refuses one at version 1.
	goplugin.Serve(fleetplugin.ServeConfig(backend))
}

// silenceClientLogs drops each log line of the Kubernetes client. The host
// keeps the last stderr lines of the plugin, and the client can print what a
// cluster answered (at a high verbosity, the bodies), which a cluster of a
// tenant chooses.
//
// The klog logger is global, so this also drops the client logs of the
// platform cluster. That is the safer default: no text of a cluster reaches
// the logs of the plugin.
func silenceClientLogs() {
	klog.SetLogger(logr.Discard())
}

// sweepIdleClients drops idle connection clients on a timer, so an idle
// client does not wait for the next call to be dropped.
func sweepIdleClients(b *agones.Backend, ttl time.Duration) {
	interval := max(ttl/2, time.Second)
	t := time.NewTicker(interval)
	defer t.Stop()
	for range t.C {
		b.SweepIdleClients()
	}
}
