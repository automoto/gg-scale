package main

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/automoto/gg-scale/internal/fleet/agones"
)

// The bounds of the client cache values, the same as the host config
// (FLEET_PLUGIN_CLIENT_CACHE_SIZE, FLEET_PLUGIN_CLIENT_IDLE_TTL).
const (
	maxClientCacheSize = 4096
	maxClientIdleTTL   = 24 * time.Hour
)

// settings are the plugin values that the server passes in the plugin
// environment. The server scrubs that environment and passes only these.
type settings struct {
	// Platform is false when the host sets GGSCALE_PLATFORM_DEFAULT=false:
	// the plugin then reads no platform cluster value and serves only calls
	// with a project connection.
	Platform         bool
	Namespace        string
	Kubeconfig       string
	ProjectIsolation bool
	K3sAPIURL        string
	K3sSAToken       string
	K3sCACertB64     string
	ClientCacheSize  int
	ClientIdleTTL    time.Duration
}

// loadSettings reads the settings. AGONES_PROJECT_ISOLATION must be given
// when the plugin has a platform cluster: a missing value must not turn
// isolation off.
func loadSettings(getenv func(string) string) (settings, error) {
	platform, err := platformDefault(getenv("GGSCALE_PLATFORM_DEFAULT"))
	if err != nil {
		return settings{}, err
	}
	size, ttl, err := cacheLimits(getenv)
	if err != nil {
		return settings{}, err
	}
	if !platform {
		return settings{ClientCacheSize: size, ClientIdleTTL: ttl}, nil
	}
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
		Platform:         true,
		Namespace:        namespace,
		Kubeconfig:       getenv("AGONES_KUBECONFIG"),
		ProjectIsolation: isolation,
		K3sAPIURL:        getenv("K3S_API_URL"),
		K3sSAToken:       getenv("K3S_SA_TOKEN"),
		K3sCACertB64:     getenv("K3S_CA_CERT_B64"),
		ClientCacheSize:  size,
		ClientIdleTTL:    ttl,
	}, nil
}

// platformDefault reads GGSCALE_PLATFORM_DEFAULT. Unset is true: a host of
// an earlier release never sets it.
func platformDefault(raw string) (bool, error) {
	if raw == "" {
		return true, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, errors.New("GGSCALE_PLATFORM_DEFAULT must be true or false")
	}
	return v, nil
}

// cacheLimits reads the client cache values. Unset is the default; a value
// that is set must be valid.
func cacheLimits(getenv func(string) string) (int, time.Duration, error) {
	size, ttl := agones.DefaultClientCacheSize, agones.DefaultClientIdleTTL
	if raw := getenv("GGSCALE_PLUGIN_CLIENT_CACHE_SIZE"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > maxClientCacheSize {
			return 0, 0, fmt.Errorf("GGSCALE_PLUGIN_CLIENT_CACHE_SIZE must be a whole number from 1 to %d", maxClientCacheSize)
		}
		size = v
	}
	if raw := getenv("GGSCALE_PLUGIN_CLIENT_IDLE_TTL"); raw != "" {
		v, err := time.ParseDuration(raw)
		if err != nil || v <= 0 || v > maxClientIdleTTL {
			return 0, 0, fmt.Errorf("GGSCALE_PLUGIN_CLIENT_IDLE_TTL must be a duration above 0 and at most %s", maxClientIdleTTL)
		}
		ttl = v
	}
	return size, ttl, nil
}

// newBackend connects with the k3s values when K3S_API_URL is set, and with
// the kubeconfig (or the in-cluster config) when it is not. Without a
// platform cluster it opens no cluster config at all.
func newBackend(s settings) (*agones.Backend, error) {
	cfg := agones.Config{
		Namespace:        s.Namespace,
		ProjectIsolation: s.ProjectIsolation,
		ClientCacheSize:  s.ClientCacheSize,
		ClientIdleTTL:    s.ClientIdleTTL,
	}
	if !s.Platform {
		cfg.NoPlatform = true
		return agones.New(cfg)
	}
	if s.K3sAPIURL != "" {
		return agones.NewFromEnvVars(cfg, s.K3sAPIURL, s.K3sSAToken, s.K3sCACertB64)
	}
	return agones.NewFromKubeconfig(cfg, s.Kubeconfig)
}
