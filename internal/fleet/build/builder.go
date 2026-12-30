// Package build wires a concrete fleet.Backend from runtime configuration.
// Each fleet backend is a plugin subprocess (FLEET_BACKEND=plugin:<name>).
//
// Per-template values (Agones Fleet name, plugin opaque config) come from
// fleet templates stored in Postgres, NOT from env vars. What this builder
// configures is host-level: which plugin to start, plus the settings that
// the Agones plugin needs to talk to its API server.
package build

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/automoto/gg-scale/internal/fleet"
	pluginbackend "github.com/automoto/gg-scale/internal/fleet/plugin"
)

// Config is the runtime input to New.
type Config struct {
	Backend       string
	Region        string
	PluginDir     string
	AgonesNS      string
	AgonesKubecfg string
	// AgonesProjectIsolation is AGONES_PROJECT_ISOLATION: see agones.Config.
	AgonesProjectIsolation bool

	// Out-of-cluster k3s auth (Dokku deploys). When all three are set the
	// Agones plugin builds its rest.Config from these instead of
	// AgonesKubecfg. K3sCACertB64 is base64-encoded PEM.
	K3sAPIURL    string
	K3sSAToken   string
	K3sCACertB64 string
}

// agonesPlugin is the name of the Agones plugin: FLEET_BACKEND=plugin:agones
// starts the binary ggscale-fleet-agones.
const agonesPlugin = "agones"

// New constructs a fleet.Backend for the configured selector. An empty or
// unrecognised value returns an error; the host wraps that into a startup
// failure rather than silently running with no allocator. The config check
// at startup refuses FLEET_BACKEND=agones first, with the full hint.
func New(c Config) (fleet.Backend, error) {
	if c.Backend == "agones" {
		return nil, fmt.Errorf("fleet: backend %q is the plugin %s now", c.Backend, fleet.AgonesBackend)
	}
	name, ok := strings.CutPrefix(c.Backend, "plugin:")
	if !ok {
		return nil, fmt.Errorf("fleet: unknown backend %q", c.Backend)
	}
	if name == "" {
		return nil, fmt.Errorf("fleet: plugin backend requires a name, e.g. plugin:ovh")
	}
	return pluginbackend.NewSupervisor(pluginbackend.SupervisorConfig{Launch: launchConfig(c, name)})
}

// launchConfig gives the Agones plugin its settings in its environment. No
// other plugin gets them.
func launchConfig(c Config, name string) pluginbackend.LaunchConfig {
	launch := pluginbackend.LaunchConfig{Dir: c.PluginDir, Name: name}
	if name != agonesPlugin {
		return launch
	}
	launch.Env = []string{
		"AGONES_NAMESPACE=" + c.AgonesNS,
		"AGONES_PROJECT_ISOLATION=" + strconv.FormatBool(c.AgonesProjectIsolation),
	}
	for _, kv := range [][2]string{
		{"AGONES_KUBECONFIG", c.AgonesKubecfg},
		{"K3S_API_URL", c.K3sAPIURL},
		{"K3S_CA_CERT_B64", c.K3sCACertB64},
	} {
		if kv[1] != "" {
			launch.Env = append(launch.Env, kv[0]+"="+kv[1])
		}
	}
	// The scrub drops a name with TOKEN in it, so the token goes on purpose.
	if c.K3sSAToken != "" {
		launch.SecretEnv = []string{"K3S_SA_TOKEN=" + c.K3sSAToken}
	}
	return launch
}
