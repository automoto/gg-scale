package build

import (
	"os"
	"slices"
	"strings"
	"testing"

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

func TestLaunchConfig_should_pass_the_proxy_values_as_secrets(t *testing.T) {
	const proxy = "HTTPS_PROXY=http://alice:pw@proxy:3128"
	t.Setenv("HTTPS_PROXY", "http://alice:pw@proxy:3128")

	launch := launchConfig(agonesConfig(), "agones")

	assert.Equal(t, []bool{true, false},
		[]bool{slices.Contains(launch.SecretEnv, proxy), slices.Contains(launch.Env, proxy)})
}
