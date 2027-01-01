package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestLoadSettings_should_refuse_a_missing_project_isolation(t *testing.T) {
	_, err := loadSettings(env(map[string]string{"AGONES_NAMESPACE": "games"}))

	assert.ErrorContains(t, err, "AGONES_PROJECT_ISOLATION")
}

func TestLoadSettings_should_refuse_a_project_isolation_that_is_not_a_boolean(t *testing.T) {
	_, err := loadSettings(env(map[string]string{"AGONES_PROJECT_ISOLATION": "maybe"}))

	assert.ErrorContains(t, err, "AGONES_PROJECT_ISOLATION")
}

func TestLoadSettings_should_read_project_isolation(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"should_read_true", "true", true},
		{"should_read_false", "false", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := loadSettings(env(map[string]string{"AGONES_PROJECT_ISOLATION": tc.value}))

			require.NoError(t, err)
			assert.Equal(t, tc.want, s.ProjectIsolation)
		})
	}
}

func TestLoadSettings_should_use_the_default_namespace_when_none_is_set(t *testing.T) {
	s, err := loadSettings(env(map[string]string{"AGONES_PROJECT_ISOLATION": "true"}))

	require.NoError(t, err)
	assert.Equal(t, "default", s.Namespace)
}

func TestLoadSettings_should_read_each_cluster_value(t *testing.T) {
	s, err := loadSettings(env(map[string]string{
		"AGONES_PROJECT_ISOLATION": "true",
		"AGONES_NAMESPACE":         "games",
		"AGONES_KUBECONFIG":        "/etc/kube/config",
		"K3S_API_URL":              "https://k3s.example.com:6443",
		"K3S_SA_TOKEN":             "token",
		"K3S_CA_CERT_B64":          "Y2E=",
	}))

	require.NoError(t, err)
	assert.Equal(t, settings{
		Platform:         true,
		Namespace:        "games",
		Kubeconfig:       "/etc/kube/config",
		ProjectIsolation: true,
		K3sAPIURL:        "https://k3s.example.com:6443",
		K3sSAToken:       "token",
		K3sCACertB64:     "Y2E=",
		ClientCacheSize:  256,
		ClientIdleTTL:    10 * time.Minute,
	}, s)
}

func TestLoadSettings_without_a_platform_default_should_not_need_project_isolation(t *testing.T) {
	_, err := loadSettings(env(map[string]string{"GGSCALE_PLATFORM_DEFAULT": "false"}))

	assert.NoError(t, err)
}

// With no platform default the plugin reads none of the platform cluster
// values, so it cannot use them for any call.
func TestLoadSettings_without_a_platform_default_should_not_read_the_cluster_values(t *testing.T) {
	s, err := loadSettings(env(map[string]string{
		"GGSCALE_PLATFORM_DEFAULT": "false",
		"AGONES_PROJECT_ISOLATION": "true",
		"AGONES_KUBECONFIG":        "/etc/kube/config",
		"K3S_API_URL":              "https://k3s.example.com:6443",
		"K3S_SA_TOKEN":             "token",
		"K3S_CA_CERT_B64":          "Y2E=",
	}))

	require.NoError(t, err)
	assert.Equal(t, settings{ClientCacheSize: 256, ClientIdleTTL: 10 * time.Minute}, s)
}

func TestLoadSettings_should_refuse_a_platform_default_that_is_not_a_boolean(t *testing.T) {
	_, err := loadSettings(env(map[string]string{"GGSCALE_PLATFORM_DEFAULT": "no-thanks", "AGONES_PROJECT_ISOLATION": "true"}))

	assert.ErrorContains(t, err, "GGSCALE_PLATFORM_DEFAULT")
}

func TestLoadSettings_should_read_the_client_cache_limits(t *testing.T) {
	s, err := loadSettings(env(map[string]string{
		"AGONES_PROJECT_ISOLATION":         "true",
		"GGSCALE_PLUGIN_CLIENT_CACHE_SIZE": "64",
		"GGSCALE_PLUGIN_CLIENT_IDLE_TTL":   "5m0s",
	}))

	require.NoError(t, err)
	assert.Equal(t, []any{64, 5 * time.Minute}, []any{s.ClientCacheSize, s.ClientIdleTTL})
}

func TestLoadSettings_should_refuse_a_bad_client_cache_limit(t *testing.T) {
	cases := []struct {
		name, key, value string
	}{
		{"should_refuse_a_size_that_is_not_a_number", "GGSCALE_PLUGIN_CLIENT_CACHE_SIZE", "many"},
		{"should_refuse_a_size_of_zero", "GGSCALE_PLUGIN_CLIENT_CACHE_SIZE", "0"},
		{"should_refuse_a_size_above_the_limit", "GGSCALE_PLUGIN_CLIENT_CACHE_SIZE", "4097"},
		{"should_refuse_a_ttl_that_is_not_a_duration", "GGSCALE_PLUGIN_CLIENT_IDLE_TTL", "soon"},
		{"should_refuse_a_ttl_of_zero", "GGSCALE_PLUGIN_CLIENT_IDLE_TTL", "0s"},
		{"should_refuse_a_negative_ttl", "GGSCALE_PLUGIN_CLIENT_IDLE_TTL", "-1m"},
		{"should_refuse_a_ttl_above_the_limit", "GGSCALE_PLUGIN_CLIENT_IDLE_TTL", "25h"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadSettings(env(map[string]string{"GGSCALE_PLATFORM_DEFAULT": "false", tc.key: tc.value}))

			assert.ErrorContains(t, err, tc.key)
		})
	}
}

// Without a platform default the plugin opens no kubeconfig and no
// in-cluster config.
func TestNewBackend_without_a_platform_default_should_not_read_a_kubeconfig(t *testing.T) {
	_, err := newBackend(settings{Kubeconfig: t.TempDir() + "/missing", ClientCacheSize: 256, ClientIdleTTL: time.Minute})

	assert.NoError(t, err)
}

func TestNewBackend_without_a_platform_default_should_refuse_a_call_without_a_connection(t *testing.T) {
	be, err := newBackend(settings{ClientCacheSize: 256, ClientIdleTTL: time.Minute})
	require.NoError(t, err)

	err = be.HealthCheck(t.Context(), nil)

	assert.ErrorIs(t, err, fleet.ErrNoPlatformDefault)
}

func TestNewBackend_should_use_the_k3s_values_when_the_api_url_is_set(t *testing.T) {
	_, err := newBackend(settings{Platform: true, Namespace: "games", K3sAPIURL: "https://k3s.example.com:6443"})

	assert.ErrorContains(t, err, "K3S_SA_TOKEN is required")
}

func TestNewBackend_should_refuse_a_kubeconfig_file_that_does_not_exist(t *testing.T) {
	_, err := newBackend(settings{Platform: true, Namespace: "games", Kubeconfig: t.TempDir() + "/missing"})

	assert.ErrorContains(t, err, "kubeconfig")
}
