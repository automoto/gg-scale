// Package build wires a concrete fleet.Backend from runtime configuration.
// Each fleet backend is a plugin subprocess (FLEET_BACKEND=plugin:<name>).
//
// Per-template values (Agones Fleet name, plugin opaque config) come from
// fleet templates stored in Postgres, NOT from env vars. What this builder
// configures is host-level: which plugin to start, plus the settings that
// the Agones plugin needs to talk to its API server.
package build

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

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

	// ProjectPlugins are the plugin names of FLEET_PROJECT_PLUGINS: the
	// plugins that serve project connections.
	ProjectPlugins []string
	// AllowedCIDRs is FLEET_CONNECTION_ALLOWED_CIDRS, sent in each connection.
	AllowedCIDRs []string
	// AllowedPorts is FLEET_CONNECTION_ALLOWED_PORTS, sent in each connection.
	AllowedPorts []uint16
	// ClientCacheSize and ClientIdleTTL limit the connection clients that a
	// project plugin keeps.
	ClientCacheSize int
	ClientIdleTTL   time.Duration
	// ManifestTimeout bounds the field list call after a plugin starts.
	ManifestTimeout time.Duration
}

// Backends are the plugin processes of the server: the platform default and
// the project plugins. A name in both lists is one process.
type Backends struct {
	// Default is the backend of FLEET_BACKEND, nil when it is empty.
	Default fleet.Backend
	// Project are the project plugins by backend name ("plugin:<name>").
	Project map[string]fleet.Backend
	// Supervisors are all started processes, the default first.
	Supervisors []*pluginbackend.Supervisor
}

// Close stops every plugin process.
func (b *Backends) Close() error {
	var errs []error
	for _, s := range b.Supervisors {
		errs = append(errs, s.Close())
	}
	return errors.Join(errs...)
}

// NewBackends starts each plugin once. A project plugin that cannot serve a
// connection (protocol version 1, or no field list) stops the start: there is
// no fallback to the platform default for a project fleet.
func NewBackends(c Config) (*Backends, error) {
	b := &Backends{Project: map[string]fleet.Backend{}}
	started := map[string]*pluginbackend.Supervisor{}
	start := func(name string) (*pluginbackend.Supervisor, error) {
		if s, ok := started[name]; ok {
			return s, nil
		}
		s, err := pluginbackend.NewSupervisor(pluginbackend.SupervisorConfig{Launch: launchConfig(c, name)})
		if err != nil {
			return nil, err
		}
		started[name] = s
		b.Supervisors = append(b.Supervisors, s)
		return s, nil
	}
	if c.Backend != "" {
		be, err := New(c)
		if err != nil {
			return nil, err
		}
		b.Default = be
		if s, ok := be.(*pluginbackend.Supervisor); ok {
			name, _ := strings.CutPrefix(c.Backend, "plugin:")
			started[name] = s
			b.Supervisors = append(b.Supervisors, s)
		}
	}
	for _, name := range c.ProjectPlugins {
		s, err := start(name)
		if err == nil {
			err = checkProjectPlugin(name, s)
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("fleet: project plugin %q: %w", name, err), b.Close())
		}
		b.Project["plugin:"+name] = s
	}
	return b, nil
}

// checkProjectPlugin refuses a plugin that cannot serve project connections.
func checkProjectPlugin(name string, be fleet.Backend) error {
	cf, ok := be.(interface {
		ConnectionFields() ([]fleet.ConnectionField, error)
	})
	if !ok {
		return fmt.Errorf("plugin %q in FLEET_PROJECT_PLUGINS serves no project connection", name)
	}
	if _, err := cf.ConnectionFields(); err != nil {
		return fmt.Errorf("plugin %q in FLEET_PROJECT_PLUGINS cannot serve a project connection: %w", name, err)
	}
	return nil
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

// launchConfig gives a plugin its environment. A project plugin gets the
// allow-list and its client cache limits; a project plugin that is not the
// platform default also gets GGSCALE_PLATFORM_DEFAULT=false and none of the
// platform cluster values. Only the Agones plugin gets the Agones settings.
func launchConfig(c Config, name string) pluginbackend.LaunchConfig {
	launch := pluginbackend.LaunchConfig{Dir: c.PluginDir, Name: name, ManifestTimeout: c.ManifestTimeout}
	platform := c.Backend == "plugin:"+name
	if slices.Contains(c.ProjectPlugins, name) {
		launch.AllowedCIDRs = c.AllowedCIDRs
		launch.AllowedPorts = c.AllowedPorts
		launch.Env = append(launch.Env,
			"GGSCALE_PLUGIN_CLIENT_CACHE_SIZE="+strconv.Itoa(c.ClientCacheSize),
			"GGSCALE_PLUGIN_CLIENT_IDLE_TTL="+c.ClientIdleTTL.String())
		if !platform {
			launch.Env = append(launch.Env, "GGSCALE_PLATFORM_DEFAULT=false")
		}
	}
	if name != agonesPlugin {
		return launch
	}
	// A proxy URL can hold a user and a password: it goes as a secret.
	launch.SecretEnv = hostEnv(proxyEnv)
	if !platform && slices.Contains(c.ProjectPlugins, name) {
		return launch
	}
	launch.Env = append(launch.Env,
		"AGONES_NAMESPACE="+c.AgonesNS,
		"AGONES_PROJECT_ISOLATION="+strconv.FormatBool(c.AgonesProjectIsolation),
	)
	for _, kv := range [][2]string{
		{"AGONES_KUBECONFIG", c.AgonesKubecfg},
		{"K3S_API_URL", c.K3sAPIURL},
		{"K3S_CA_CERT_B64", c.K3sCACertB64},
	} {
		if kv[1] != "" {
			launch.Env = append(launch.Env, kv[0]+"="+kv[1])
		}
	}
	launch.Env = append(launch.Env, hostEnv(kubernetesClientEnv)...)
	// The scrub drops a name with TOKEN in it, so the token goes on purpose.
	if c.K3sSAToken != "" {
		launch.SecretEnv = append(launch.SecretEnv, "K3S_SA_TOKEN="+c.K3sSAToken)
	}
	return launch
}

// kubernetesClientEnv are the host values that the Kubernetes client reads
// for the in-cluster config and the default kubeconfig.
var kubernetesClientEnv = []string{"KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT", "KUBECONFIG"}

// proxyEnv are the proxy values that the Go HTTP client reads.
var proxyEnv = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}

// hostEnv returns NAME=value for each name that the server environment sets.
func hostEnv(names []string) []string {
	var out []string
	for _, name := range names {
		if v, ok := os.LookupEnv(name); ok {
			out = append(out, name+"="+v)
		}
	}
	return out
}
