package main

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/automoto/gg-scale/internal/fleet/agones"
)

// settings are the plugin values that the server passes in the plugin
// environment. The server scrubs that environment and passes only these.
type settings struct {
	Namespace        string
	Kubeconfig       string
	ProjectIsolation bool
	K3sAPIURL        string
	K3sSAToken       string
	K3sCACertB64     string
}

// loadSettings reads the settings. AGONES_PROJECT_ISOLATION must be given:
// a missing value must not turn isolation off.
func loadSettings(getenv func(string) string) (settings, error) {
	raw := getenv("AGONES_PROJECT_ISOLATION")
	if raw == "" {
		return settings{}, errors.New("AGONES_PROJECT_ISOLATION must be set to true or false")
	}
	isolation, err := strconv.ParseBool(raw)
	if err != nil {
		return settings{}, fmt.Errorf("AGONES_PROJECT_ISOLATION must be true or false: %w", err)
	}
	namespace := getenv("AGONES_NAMESPACE")
	if namespace == "" {
		namespace = "default"
	}
	return settings{
		Namespace:        namespace,
		Kubeconfig:       getenv("AGONES_KUBECONFIG"),
		ProjectIsolation: isolation,
		K3sAPIURL:        getenv("K3S_API_URL"),
		K3sSAToken:       getenv("K3S_SA_TOKEN"),
		K3sCACertB64:     getenv("K3S_CA_CERT_B64"),
	}, nil
}

// newBackend connects with the k3s values when K3S_API_URL is set, and with
// the kubeconfig (or the in-cluster config) when it is not.
func newBackend(s settings) (*agones.Backend, error) {
	cfg := agones.Config{Namespace: s.Namespace, ProjectIsolation: s.ProjectIsolation}
	if s.K3sAPIURL != "" {
		return agones.NewFromEnvVars(cfg, s.K3sAPIURL, s.K3sSAToken, s.K3sCACertB64)
	}
	return agones.NewFromKubeconfig(cfg, s.Kubeconfig)
}
