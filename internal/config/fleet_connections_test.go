package config_test

import (
	"bytes"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
)

const testRootKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fleetEnv is the development environment with fleets on.
func fleetEnv(t *testing.T) {
	t.Helper()
	devEnv(t)
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("FEATURE_FLEET_ENABLED", "true")
	for _, name := range fleetConnectionVars {
		t.Setenv(name, "")
	}
}

var fleetConnectionVars = []string{
	"FLEET_BACKEND", "FLEET_PROJECT_PLUGINS", "FLEET_CONNECTION_ALLOWED_CIDRS",
	"FLEET_MAX_CONNECTIONS_PER_PROJECT", "FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT",
	"FLEET_CONNECTION_CALL_TIMEOUT", "FLEET_CONNECTION_TEST_TIMEOUT", "FLEET_CONNECTION_TESTS_PER_MINUTE",
	"FLEET_CONNECTION_PROBE_TIMEOUT", "FLEET_CONNECTION_PROBE_CONCURRENCY", "FLEET_CONNECTION_PROBES_PER_RUN",
	"FLEET_CONNECTION_STOPS_PER_RUN", "FLEET_CONNECTION_JOB_BUDGET",
	"FLEET_PLUGIN_CLIENT_CACHE_SIZE", "FLEET_PLUGIN_CLIENT_IDLE_TTL",
}

func TestLoad_should_default_the_fleet_connection_values(t *testing.T) {
	// Arrange
	fleetEnv(t)

	// Act
	cfg, err := config.Load()

	// Assert
	require.NoError(t, err)
	assert.Equal(t,
		[]any{[]string(nil), []string(nil), 5, 2, 30 * time.Second, 15 * time.Second, 6, 5 * time.Second, 4, 20, 20, 30 * time.Second, 256, 10 * time.Minute},
		[]any{cfg.FleetProjectPlugins, cfg.FleetConnectionAllowedCIDRs, cfg.FleetMaxConnectionsPerProject,
			cfg.FleetConnectionMaxCallsInFlight, cfg.FleetConnectionCallTimeout, cfg.FleetConnectionTestTimeout,
			cfg.FleetConnectionTestsPerMinute, cfg.FleetConnectionProbeTimeout, cfg.FleetConnectionProbeConcurrency,
			cfg.FleetConnectionProbesPerRun, cfg.FleetConnectionStopsPerRun, cfg.FleetConnectionJobBudget,
			cfg.FleetPluginClientCacheSize, cfg.FleetPluginClientIdleTTL})
}

func TestLoad_should_read_the_project_plugins_and_the_allowed_cidrs(t *testing.T) {
	// Arrange
	fleetEnv(t)
	t.Setenv("SERVER_ENC_KEY", testRootKey)
	t.Setenv("FLEET_PROJECT_PLUGINS", "agones, gamelift")
	t.Setenv("FLEET_CONNECTION_ALLOWED_CIDRS", "10.20.0.0/16, fd00:1::/64")

	// Act
	cfg, err := config.Load()

	// Assert
	require.NoError(t, err)
	assert.Equal(t,
		[]any{[]string{"agones", "gamelift"}, []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("fd00:1::/64")}},
		[]any{cfg.FleetProjectPlugins, cfg.FleetConnectionAllowedPrefixes()})
}

func TestLoad_should_refuse_a_fleet_connection_limit_below_one(t *testing.T) {
	for _, name := range []string{
		"FLEET_MAX_CONNECTIONS_PER_PROJECT", "FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT", "FLEET_CONNECTION_TESTS_PER_MINUTE",
		"FLEET_CONNECTION_PROBE_CONCURRENCY", "FLEET_CONNECTION_PROBES_PER_RUN", "FLEET_CONNECTION_STOPS_PER_RUN",
		"FLEET_PLUGIN_CLIENT_CACHE_SIZE",
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			fleetEnv(t)
			t.Setenv(name, "0")

			// Act
			_, err := config.Load()

			// Assert
			assert.EqualError(t, err, name+": must be a positive integer")
		})
	}
}

func TestLoad_should_refuse_a_fleet_connection_time_of_zero(t *testing.T) {
	for _, name := range []string{
		"FLEET_CONNECTION_CALL_TIMEOUT", "FLEET_CONNECTION_TEST_TIMEOUT", "FLEET_CONNECTION_PROBE_TIMEOUT",
		"FLEET_CONNECTION_JOB_BUDGET", "FLEET_PLUGIN_CLIENT_IDLE_TTL",
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			fleetEnv(t)
			t.Setenv(name, "0s")

			// Act
			_, err := config.Load()

			// Assert
			assert.ErrorContains(t, err, name)
		})
	}
}

// The cleanup job has one worker that River stops after one minute, so the
// connection work of one run must end well before it.
func TestLoad_should_refuse_a_connection_job_budget_above_45s(t *testing.T) {
	// Arrange
	fleetEnv(t)
	t.Setenv("FLEET_CONNECTION_JOB_BUDGET", "46s")

	// Act
	_, err := config.Load()

	// Assert
	assert.ErrorContains(t, err, "FLEET_CONNECTION_JOB_BUDGET")
}

func TestLoad_should_accept_a_connection_job_budget_of_45s(t *testing.T) {
	fleetEnv(t)
	t.Setenv("FLEET_CONNECTION_JOB_BUDGET", "45s")

	_, err := config.Load()

	assert.NoError(t, err)
}

func TestLoad_should_refuse_a_bad_allowed_cidr(t *testing.T) {
	for _, value := range []string{"not-a-cidr", "10.0.0.1", "10.0.0.1/33", "fe80::1%eth0/64"} {
		t.Run(value, func(t *testing.T) {
			// Arrange
			fleetEnv(t)
			t.Setenv("FLEET_CONNECTION_ALLOWED_CIDRS", value)

			// Act
			_, err := config.Load()

			// Assert
			assert.ErrorContains(t, err, "FLEET_CONNECTION_ALLOWED_CIDRS")
		})
	}
}

func TestLoad_should_refuse_a_bad_project_plugin_name(t *testing.T) {
	for _, value := range []string{"Agones", "plugin:agones", "../agones", "-agones", "agones,agones"} {
		t.Run(value, func(t *testing.T) {
			// Arrange
			fleetEnv(t)
			t.Setenv("SERVER_ENC_KEY", testRootKey)
			t.Setenv("FLEET_PROJECT_PLUGINS", value)

			// Act
			_, err := config.Load()

			// Assert
			assert.ErrorContains(t, err, "FLEET_PROJECT_PLUGINS")
		})
	}
}

// Connection credentials are sealed only under the data key, which needs the
// root key.
func TestConfig_should_refuse_project_plugins_without_a_root_key(t *testing.T) {
	// Arrange
	fleetEnv(t)
	t.Setenv("FLEET_PROJECT_PLUGINS", "agones")

	// Act
	_, err := config.Load()

	// Assert
	assert.ErrorContains(t, err, "FLEET_PROJECT_PLUGINS needs SERVER_ENC_KEY")
}

func TestConfig_should_accept_project_plugins_with_a_root_key_and_no_platform_default(t *testing.T) {
	fleetEnv(t)
	t.Setenv("SERVER_ENC_KEY", testRootKey)
	t.Setenv("FLEET_PROJECT_PLUGINS", "agones")

	_, err := config.Load()

	assert.NoError(t, err)
}

func TestConfig_should_refuse_project_plugins_while_fleets_are_off(t *testing.T) {
	// Arrange
	fleetEnv(t)
	t.Setenv("FEATURE_FLEET_ENABLED", "false")
	t.Setenv("SERVER_ENC_KEY", testRootKey)
	t.Setenv("FLEET_PROJECT_PLUGINS", "agones")

	// Act
	_, err := config.Load()

	// Assert
	assert.ErrorContains(t, err, "FLEET_PROJECT_PLUGINS")
}

// The allow-list is global: it opens the private networks to the connections
// of every tenant with the grant, so the start says so.
func TestValidate_should_warn_when_the_connection_allow_list_is_set(t *testing.T) {
	// Arrange
	c := baseProd()
	c.FleetConnectionAllowedCIDRs = []string{"10.20.0.0/16"}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// Act
	err := c.Validate()

	// Assert
	assert.Equal(t, []any{nil, true}, []any{err, bytes.Contains(logs.Bytes(), []byte("FLEET_CONNECTION_ALLOWED_CIDRS"))})
}

func TestValidate_should_keep_a_platform_default_config_without_project_plugins_valid(t *testing.T) {
	c := baseProd()

	assert.Equal(t, []any{nil, 0}, []any{c.Validate(), len(c.FleetProjectPlugins)})
}
