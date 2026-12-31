package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		Namespace:        "games",
		Kubeconfig:       "/etc/kube/config",
		ProjectIsolation: true,
		K3sAPIURL:        "https://k3s.example.com:6443",
		K3sSAToken:       "token",
		K3sCACertB64:     "Y2E=",
	}, s)
}

func TestNewBackend_should_use_the_k3s_values_when_the_api_url_is_set(t *testing.T) {
	_, err := newBackend(settings{Namespace: "games", K3sAPIURL: "https://k3s.example.com:6443"})

	assert.ErrorContains(t, err, "K3S_SA_TOKEN is required")
}

func TestNewBackend_should_refuse_a_kubeconfig_file_that_does_not_exist(t *testing.T) {
	_, err := newBackend(settings{Namespace: "games", Kubeconfig: t.TempDir() + "/missing"})

	assert.ErrorContains(t, err, "kubeconfig")
}
