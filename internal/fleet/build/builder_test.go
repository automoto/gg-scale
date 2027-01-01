package build

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
	"github.com/automoto/gg-scale/internal/fleet"
)

func agonesConfig() Config {
	return Config{
		Backend:                "plugin:agones",
		PluginDir:              "/etc/ggscale/plugins",
		AgonesNS:               "games",
		AgonesKubecfg:          "/etc/kube/config",
		AgonesProjectIsolation: true,
		K3sAPIURL:              "https://k3s.example.com:6443",
		K3sSAToken:             "cluster-token",
		K3sCACertB64:           "Y2E=",
	}
}

func TestLaunchConfig_should_pass_the_agones_settings_to_the_agones_plugin(t *testing.T) {
	env := launchConfig(agonesConfig(), "agones").CommandEnv()

	assert.Subset(t, env, []string{
		"AGONES_NAMESPACE=games",
		"AGONES_KUBECONFIG=/etc/kube/config",
		"AGONES_PROJECT_ISOLATION=true",
		"K3S_API_URL=https://k3s.example.com:6443",
		"K3S_SA_TOKEN=cluster-token",
		"K3S_CA_CERT_B64=Y2E=",
	})
}

func TestLaunchConfig_should_pass_project_isolation_off_as_false(t *testing.T) {
	c := agonesConfig()
	c.AgonesProjectIsolation = false

	env := launchConfig(c, "agones").CommandEnv()

	assert.Contains(t, env, "AGONES_PROJECT_ISOLATION=false")
}

func TestLaunchConfig_should_leave_out_the_agones_settings_that_are_not_set(t *testing.T) {
	c := Config{Backend: "plugin:agones", AgonesNS: "games", AgonesProjectIsolation: true}

	env := launchConfig(c, "agones").CommandEnv()

	assert.Empty(t, envNames(env, "AGONES_KUBECONFIG", "K3S_API_URL", "K3S_SA_TOKEN", "K3S_CA_CERT_B64"))
}

func TestLaunchConfig_should_not_pass_a_server_secret_to_the_agones_plugin(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@db/ggscale")
	t.Setenv("JWT_SIGNING_KEY", "server-signing-key")
	t.Setenv("SERVER_ENC_KEY", "server-enc-key")

	env := launchConfig(agonesConfig(), "agones").CommandEnv()

	assert.Empty(t, envNames(env, "DATABASE_URL", "JWT_SIGNING_KEY", "SERVER_ENC_KEY"))
}

func TestLaunchConfig_should_not_pass_the_agones_settings_to_another_plugin(t *testing.T) {
	env := launchConfig(agonesConfig(), "example").CommandEnv()

	assert.Empty(t, envNames(env, "AGONES_NAMESPACE", "AGONES_KUBECONFIG", "AGONES_PROJECT_ISOLATION", "K3S_API_URL", "K3S_SA_TOKEN", "K3S_CA_CERT_B64"))
}

func TestNew_should_refuse_the_old_agones_backend_and_name_the_plugin(t *testing.T) {
	_, err := New(Config{Backend: "agones"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "plugin:agones")
}

// envNames returns the entries of env whose name is one of names.
func envNames(env []string, names ...string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		for _, n := range names {
			if name == n {
				out = append(out, kv)
			}
		}
	}
	return out
}

func TestAgonesBackend_should_match_the_config_value(t *testing.T) {
	assert.Equal(t, config.AgonesFleetBackend, fleet.AgonesBackend)
}

// The Kubernetes client of the Agones plugin reads these host values.
var agonesClientEnv = []string{
	"KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT", "KUBECONFIG",
	"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy",
}

func setAgonesClientEnv(t *testing.T) {
	t.Helper()
	for _, name := range agonesClientEnv {
		t.Setenv(name, "value-of-"+name)
	}
}

func TestLaunchConfig_should_pass_the_kubernetes_client_values_to_the_agones_plugin(t *testing.T) {
	setAgonesClientEnv(t)
	env := launchConfig(agonesConfig(), "agones").CommandEnv()

	for _, name := range agonesClientEnv {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, env, name+"=value-of-"+name)
		})
	}
}

func TestLaunchConfig_should_not_pass_the_kubernetes_client_values_to_another_plugin(t *testing.T) {
	setAgonesClientEnv(t)

	env := launchConfig(agonesConfig(), "example").CommandEnv()

	assert.Empty(t, envNames(env, agonesClientEnv...))
}

func TestLaunchConfig_should_leave_out_the_kubernetes_client_values_that_are_not_set(t *testing.T) {
	for _, name := range agonesClientEnv {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}

	env := launchConfig(agonesConfig(), "agones").CommandEnv()

	assert.Empty(t, envNames(env, agonesClientEnv...))
}

func projectConfig(backend string) Config {
	c := agonesConfig()
	c.Backend = backend
	c.ProjectPlugins = []string{"agones"}
	c.AllowedCIDRs = []string{"10.0.0.0/8"}
	c.ClientCacheSize = 64
	c.ClientIdleTTL = 5 * time.Minute
	return c
}

func TestLaunchConfig_should_send_the_allow_list_to_a_project_plugin(t *testing.T) {
	launch := launchConfig(projectConfig("plugin:agones"), "agones")

	assert.Equal(t, []string{"10.0.0.0/8"}, launch.AllowedCIDRs)
}

func TestLaunchConfig_should_send_the_allowed_ports_to_a_project_plugin(t *testing.T) {
	c := projectConfig("plugin:agones")
	c.AllowedPorts = []uint16{8443}

	launch := launchConfig(c, "agones")

	assert.Equal(t, []uint16{8443}, launch.AllowedPorts)
}

func TestLaunchConfig_should_pass_the_field_list_timeout_to_each_plugin(t *testing.T) {
	c := projectConfig("plugin:agones")
	c.ManifestTimeout = 3 * time.Second

	launch := launchConfig(c, "agones")

	assert.Equal(t, 3*time.Second, launch.ManifestTimeout)
}

func TestLaunchConfig_should_send_the_client_cache_values(t *testing.T) {
	env := launchConfig(projectConfig("plugin:agones"), "agones").CommandEnv()

	assert.Subset(t, env, []string{"GGSCALE_PLUGIN_CLIENT_CACHE_SIZE=64", "GGSCALE_PLUGIN_CLIENT_IDLE_TTL=5m0s"})
}

func TestLaunchConfig_should_send_no_allow_list_to_a_plugin_that_is_only_the_platform_default(t *testing.T) {
	c := projectConfig("plugin:agones")
	c.ProjectPlugins = nil

	launch := launchConfig(c, "agones")

	assert.Equal(t, []any{0, 0}, []any{len(launch.AllowedCIDRs), len(envNames(launch.CommandEnv(), "GGSCALE_PLUGIN_CLIENT_CACHE_SIZE", "GGSCALE_PLUGIN_CLIENT_IDLE_TTL", "GGSCALE_PLATFORM_DEFAULT"))})
}

func TestLaunchConfig_should_start_a_project_only_plugin_with_no_platform_default(t *testing.T) {
	env := launchConfig(projectConfig(""), "agones").CommandEnv()

	assert.Contains(t, env, "GGSCALE_PLATFORM_DEFAULT=false")
}

func TestLaunchConfig_should_send_no_platform_cluster_values_to_a_project_only_plugin(t *testing.T) {
	setAgonesClientEnv(t)

	launch := launchConfig(projectConfig("plugin:other"), "agones")

	assert.Equal(t, []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"},
		envKeys(envNames(launch.CommandEnv(), append(agonesClientEnv, "AGONES_NAMESPACE", "AGONES_KUBECONFIG", "AGONES_PROJECT_ISOLATION", "K3S_API_URL", "K3S_SA_TOKEN", "K3S_CA_CERT_B64")...)))
}

func TestLaunchConfig_should_keep_the_platform_values_of_a_plugin_in_both_lists(t *testing.T) {
	env := launchConfig(projectConfig("plugin:agones"), "agones").CommandEnv()

	assert.Equal(t, []any{true, 0}, []any{slices.Contains(env, "AGONES_NAMESPACE=games"), len(envNames(env, "GGSCALE_PLATFORM_DEFAULT"))})
}

// envKeys returns the names of env entries.
func envKeys(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		out = append(out, name)
	}
	return out
}

type fieldsBackend struct {
	fleet.Backend
	err error
}

func (b fieldsBackend) ConnectionFields() ([]fleet.ConnectionField, error) {
	return []fleet.ConnectionField{{Key: "api_url"}}, b.err
}

func TestCheckProjectPlugin_should_refuse_a_plugin_that_cannot_serve_a_connection(t *testing.T) {
	tests := map[string]fleet.Backend{
		"too old":        fieldsBackend{err: fleet.ErrPluginTooOld},
		"no field list":  fieldsBackend{err: errors.New("no fields")},
		"no fields call": struct{ fleet.Backend }{},
	}
	for name, be := range tests {
		t.Run(name, func(t *testing.T) {
			err := checkProjectPlugin("agones", be)

			assert.ErrorContains(t, err, "FLEET_PROJECT_PLUGINS")
		})
	}
}

func TestCheckProjectPlugin_should_accept_a_plugin_with_a_field_list(t *testing.T) {
	assert.NoError(t, checkProjectPlugin("agones", fieldsBackend{}))
}

func TestNewBackends_should_start_nothing_when_no_plugin_is_set(t *testing.T) {
	b, err := NewBackends(Config{})

	require.NoError(t, err)
	assert.Equal(t, []any{nil, 0}, []any{b.Default, len(b.Project)})
}

func TestLaunchConfig_should_pass_the_proxy_values_as_secrets(t *testing.T) {
	const proxy = "HTTPS_PROXY=http://alice:pw@proxy:3128"
	t.Setenv("HTTPS_PROXY", "http://alice:pw@proxy:3128")

	launch := launchConfig(agonesConfig(), "agones")

	assert.Equal(t, []bool{true, false},
		[]bool{slices.Contains(launch.SecretEnv, proxy), slices.Contains(launch.Env, proxy)})
}
