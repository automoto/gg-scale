package config_test

import (
	"bytes"
	"log/slog"
	"net/netip"
	"strings"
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
	"FLEET_BACKEND", "FLEET_PROJECT_PLUGINS", "FLEET_CONNECTION_ALLOWED_CIDRS", "FLEET_CONNECTION_ALLOWED_PORTS",
	"FLEET_MAX_CONNECTIONS_PER_PROJECT", "FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT",
	"FLEET_CONNECTION_CALL_TIMEOUT", "FLEET_CONNECTION_TEST_TIMEOUT", "FLEET_CONNECTION_TESTS_PER_MINUTE",
	"FLEET_CONNECTION_JOB_CALL_TIMEOUT", "FLEET_CONNECTION_JOB_CONCURRENCY", "FLEET_CONNECTION_PROBES_PER_RUN",
	"FLEET_CONNECTION_STOPS_PER_RUN", "FLEET_CONNECTION_JOB_BUDGET", "FLEET_CONNECTION_RESULT_WRITE_TIMEOUT",
	"FLEET_CONNECTION_FAILURE_MEMORY", "FLEET_START_TIMEOUT", "FLEET_STALE_START_AGE",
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
		[]any{[]string(nil), []string(nil), 5, 2, 30 * time.Second, 15 * time.Second, 6, 5 * time.Second, 8, 20, 20, 30 * time.Second, 256, 10 * time.Minute},
		[]any{cfg.FleetProjectPlugins, cfg.FleetConnectionAllowedCIDRs, cfg.FleetMaxConnectionsPerProject,
			cfg.FleetConnectionMaxCallsInFlight, cfg.FleetConnectionCallTimeout, cfg.FleetConnectionTestTimeout,
			cfg.FleetConnectionTestsPerMinute, cfg.FleetConnectionJobCallTimeout, cfg.FleetConnectionJobConcurrency,
			cfg.FleetConnectionProbesPerRun, cfg.FleetConnectionStopsPerRun, cfg.FleetConnectionJobBudget,
			cfg.FleetPluginClientCacheSize, cfg.FleetPluginClientIdleTTL})
}

func TestLoad_should_default_the_start_and_job_result_times(t *testing.T) {
	fleetEnv(t)

	cfg, err := config.Load()

	require.NoError(t, err)
	assert.Equal(t, []time.Duration{5 * time.Minute, 10 * time.Minute, 2 * time.Second, time.Hour},
		[]time.Duration{cfg.FleetStartTimeout, cfg.FleetStaleStartAge, cfg.FleetConnectionResultWriteTimeout, cfg.FleetConnectionFailureMemory})
}

// A start with its cleanup (two minutes) must end before the stale start
// age, after which a stop may release its row.
func TestLoad_start_timeout_should_stay_below_the_stale_start_age(t *testing.T) {
	tests := []struct {
		start, stale string
		ok           bool
	}{
		{"5m", "10m", true},
		{"7m59s", "10m", true},
		{"8m", "10m", false},
		{"10m", "10m", false},
		{"15m", "10m", false},
		{"20m", "30m", true},
	}
	for _, tt := range tests {
		t.Run(tt.start+"_"+tt.stale, func(t *testing.T) {
			fleetEnv(t)
			t.Setenv("FLEET_START_TIMEOUT", tt.start)
			t.Setenv("FLEET_STALE_START_AGE", tt.stale)

			_, err := config.Load()

			if tt.ok {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, "FLEET_START_TIMEOUT")
		})
	}
}

// The writes after a plugin call can run past the end of a part: two of
// them take time from the next part and, after the last part, from the
// minute of the job.
func TestLoad_result_write_timeout_should_fit_the_job_budget(t *testing.T) {
	tests := []struct {
		budget, write, name string
		ok                  bool
	}{
		{"30s", "2s", "", true},
		{"30s", "4900ms", "", true},
		{"30s", "5s", "FLEET_CONNECTION_RESULT_WRITE_TIMEOUT", false},
		{"12s", "2s", "FLEET_CONNECTION_RESULT_WRITE_TIMEOUT", false},
		{"45s", "2500ms", "", true},
		{"45s", "2600ms", "FLEET_CONNECTION_JOB_BUDGET", false},
	}
	for _, tt := range tests {
		t.Run(tt.budget+"_"+tt.write, func(t *testing.T) {
			fleetEnv(t)
			t.Setenv("FLEET_CONNECTION_JOB_BUDGET", tt.budget)
			t.Setenv("FLEET_CONNECTION_JOB_CALL_TIMEOUT", "2s")
			t.Setenv("FLEET_CONNECTION_RESULT_WRITE_TIMEOUT", tt.write)

			_, err := config.Load()

			if tt.ok {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.name+` "`)
		})
	}
}

func TestLoad_should_give_the_connection_forget_timeout_a_default(t *testing.T) {
	fleetEnv(t)

	cfg, err := config.Load()

	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, cfg.FleetConnectionForgetTimeout)
}

func TestLoad_should_allow_the_connection_ports_443_and_6443_by_default(t *testing.T) {
	for name, v := range map[string]string{"unset": "", "only commas": " , "} {
		t.Run(name, func(t *testing.T) {
			fleetEnv(t)
			t.Setenv("FLEET_CONNECTION_ALLOWED_PORTS", v)

			cfg, err := config.Load()

			require.NoError(t, err)
			assert.Equal(t, []uint16{443, 6443}, cfg.FleetConnectionAllowedPortList())
		})
	}
}

func TestLoad_should_read_the_allowed_connection_ports(t *testing.T) {
	fleetEnv(t)
	t.Setenv("FLEET_CONNECTION_ALLOWED_PORTS", "8443, 443")

	cfg, err := config.Load()

	require.NoError(t, err)
	assert.Equal(t, []uint16{8443, 443}, cfg.FleetConnectionAllowedPortList())
}

func TestLoad_should_refuse_a_bad_allowed_connection_port(t *testing.T) {
	cases := map[string]string{
		"zero":           "0",
		"above 65535":    "65536",
		"negative":       "-1",
		"not a number":   "https",
		"17 entries":     "1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17",
		"the same twice": "443,443",
	}
	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			fleetEnv(t)
			t.Setenv("FLEET_CONNECTION_ALLOWED_PORTS", v)

			_, err := config.Load()

			assert.ErrorContains(t, err, "FLEET_CONNECTION_ALLOWED_PORTS")
		})
	}
}

func TestLoad_should_refuse_a_connection_forget_timeout_out_of_range(t *testing.T) {
	for _, v := range []string{"0s", "-1s", "31s"} {
		t.Run(v, func(t *testing.T) {
			fleetEnv(t)
			t.Setenv("FLEET_CONNECTION_FORGET_TIMEOUT", v)

			_, err := config.Load()

			assert.ErrorContains(t, err, "FLEET_CONNECTION_FORGET_TIMEOUT")
		})
	}
}

func TestLoad_should_give_the_connection_job_limits_a_default(t *testing.T) {
	fleetEnv(t)

	cfg, err := config.Load()

	require.NoError(t, err)
	assert.Equal(t, []any{5 * time.Minute, 10, 1000},
		[]any{cfg.FleetConnectionProbeAge, cfg.FleetConnectionReleaseAfterFailedStops, cfg.FleetReleaseCandidatesMax})
}

func TestLoad_should_refuse_a_connection_job_limit_out_of_range(t *testing.T) {
	cases := map[string][2]string{
		"probe age zero":           {"FLEET_CONNECTION_PROBE_AGE", "0s"},
		"probe age of two days":    {"FLEET_CONNECTION_PROBE_AGE", "48h"},
		"failed stops zero":        {"FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS", "0"},
		"failed stops 1001":        {"FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS", "1001"},
		"release candidates zero":  {"FLEET_RELEASE_CANDIDATES_MAX", "0"},
		"release candidates 10001": {"FLEET_RELEASE_CANDIDATES_MAX", "10001"},
		"write timeout zero":       {"FLEET_CONNECTION_RESULT_WRITE_TIMEOUT", "0s"},
		"write timeout 6s":         {"FLEET_CONNECTION_RESULT_WRITE_TIMEOUT", "6s"},
		"failure memory zero":      {"FLEET_CONNECTION_FAILURE_MEMORY", "0s"},
		"failure memory 25h":       {"FLEET_CONNECTION_FAILURE_MEMORY", "25h"},
		"concurrency 65":           {"FLEET_CONNECTION_JOB_CONCURRENCY", "65"},
		"start timeout zero":       {"FLEET_START_TIMEOUT", "0s"},
		"start timeout 31m":        {"FLEET_START_TIMEOUT", "31m"},
		"stale start age zero":     {"FLEET_STALE_START_AGE", "0s"},
		"stale start age 121m":     {"FLEET_STALE_START_AGE", "121m"},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			fleetEnv(t)
			t.Setenv(kv[0], kv[1])

			_, err := config.Load()

			assert.ErrorContains(t, err, kv[0])
		})
	}
}

func TestLoad_should_give_the_plugin_field_list_timeout_a_default(t *testing.T) {
	fleetEnv(t)

	cfg, err := config.Load()

	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, cfg.FleetPluginManifestTimeout)
}

func TestLoad_should_refuse_a_plugin_field_list_timeout_out_of_range(t *testing.T) {
	for _, v := range []string{"0s", "-1s", "2m"} {
		t.Run(v, func(t *testing.T) {
			fleetEnv(t)
			t.Setenv("FLEET_PLUGIN_MANIFEST_TIMEOUT", v)

			_, err := config.Load()

			assert.ErrorContains(t, err, "FLEET_PLUGIN_MANIFEST_TIMEOUT")
		})
	}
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
		"FLEET_CONNECTION_JOB_CONCURRENCY", "FLEET_CONNECTION_PROBES_PER_RUN", "FLEET_CONNECTION_STOPS_PER_RUN",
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
		"FLEET_CONNECTION_CALL_TIMEOUT", "FLEET_CONNECTION_TEST_TIMEOUT", "FLEET_CONNECTION_JOB_CALL_TIMEOUT",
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

// The allow-list opens private networks only: a public range or the whole
// address space would let a tenant reach any host from the server.
func TestLoad_allowed_cidr_should_be_inside_a_private_range(t *testing.T) {
	tests := []struct {
		value string
		ok    bool
	}{
		{"10.20.0.0/16", true},
		{"10.0.0.0/8", true},
		{"172.16.0.0/12", true},
		{"172.20.1.0/24", true},
		{"192.168.0.0/16", true},
		{"100.64.0.0/10", true},
		{"127.0.0.0/8", true},
		{"fc00::/7", true},
		{"fd00:1::/64", true},
		{"::1/128", true},
		{"0.0.0.0/0", false},
		{"::/0", false},
		{"8.8.8.0/24", false},
		{"10.0.0.0/7", false},
		{"172.16.0.0/11", false},
		{"100.0.0.0/8", false},
		{"2606:4700::/32", false},
		{"fc00::/6", false},
		{"::ffff:10.0.0.0/104", false},
		{"169.254.0.0/16", false},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			// Arrange
			fleetEnv(t)
			t.Setenv("FLEET_CONNECTION_ALLOWED_CIDRS", "10.1.0.0/16,"+tt.value)

			// Act
			_, err := config.Load()

			// Assert
			if tt.ok {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, `FLEET_CONNECTION_ALLOWED_CIDRS "`+tt.value+`"`)
		})
	}
}

// Each limit has a plain upper value, so a typing error cannot open many
// plugin calls, clients or tests at once, or keep a call open for hours.
func TestLoad_should_refuse_a_fleet_connection_value_above_its_limit(t *testing.T) {
	tests := []struct {
		name, over, max, limit string
	}{
		{"FLEET_PLUGIN_CLIENT_CACHE_SIZE", "4097", "4096", "4096"},
		{"FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT", "65", "64", "64"},
		{"FLEET_CONNECTION_TESTS_PER_MINUTE", "61", "60", "60"},
		{"FLEET_CONNECTION_CALL_TIMEOUT", "121s", "120s", "2m0s"},
		{"FLEET_CONNECTION_TEST_TIMEOUT", "61s", "60s", "1m0s"},
		{"FLEET_CONNECTION_JOB_CALL_TIMEOUT", "16s", "15s", "15s"},
		{"FLEET_PLUGIN_CLIENT_IDLE_TTL", "25h", "24h", "24h0m0s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fleetEnv(t)
			t.Setenv("FLEET_CONNECTION_JOB_BUDGET", "45s")
			t.Setenv(tt.name, tt.over)

			_, err := config.Load()

			assert.ErrorContains(t, err, tt.name+` "`)
			assert.ErrorContains(t, err, tt.limit+" or less")
		})
		t.Run(tt.name+"_at_the_limit", func(t *testing.T) {
			fleetEnv(t)
			t.Setenv("FLEET_CONNECTION_JOB_BUDGET", "45s")
			t.Setenv(tt.name, tt.max)

			_, err := config.Load()

			assert.NoError(t, err)
		})
	}
}

// Each of the three parts of the connection work gets one third of the
// budget, so a call that may run longer cannot finish inside its part.
func TestLoad_should_refuse_a_job_call_timeout_above_a_third_of_the_job_budget(t *testing.T) {
	// Arrange
	fleetEnv(t)
	t.Setenv("FLEET_CONNECTION_JOB_BUDGET", "30s")
	t.Setenv("FLEET_CONNECTION_JOB_CALL_TIMEOUT", "11s")

	// Act
	_, err := config.Load()

	// Assert
	assert.ErrorContains(t, err, "FLEET_CONNECTION_JOB_CALL_TIMEOUT")
}

func TestLoad_job_budget_of_zero_should_be_refused_for_itself(t *testing.T) {
	fleetEnv(t)
	t.Setenv("FLEET_CONNECTION_JOB_BUDGET", "0s")

	_, err := config.Load()

	assert.EqualError(t, err, `FLEET_CONNECTION_JOB_BUDGET "0s": must be a positive duration`)
}

func TestLoad_should_accept_a_job_call_timeout_equal_to_a_third_of_the_job_budget(t *testing.T) {
	fleetEnv(t)
	t.Setenv("FLEET_CONNECTION_JOB_BUDGET", "30s")
	t.Setenv("FLEET_CONNECTION_JOB_CALL_TIMEOUT", "10s")

	_, err := config.Load()

	assert.NoError(t, err)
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

// grpc-go writes each message of the plugin channel to a file when this
// value is set, the credentials of a connection too.
func TestConfig_should_refuse_project_plugins_with_the_grpc_binary_log_on(t *testing.T) {
	// Arrange
	fleetEnv(t)
	t.Setenv("SERVER_ENC_KEY", testRootKey)
	t.Setenv("FLEET_PROJECT_PLUGINS", "agones")
	t.Setenv("GRPC_BINARY_LOG_FILTER", "*")

	// Act
	_, err := config.Load()

	// Assert
	assert.ErrorContains(t, err, "GRPC_BINARY_LOG_FILTER")
}

func TestConfig_should_accept_the_grpc_binary_log_without_project_plugins(t *testing.T) {
	fleetEnv(t)
	t.Setenv("GRPC_BINARY_LOG_FILTER", "*")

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

// Loopback opens the services of the host itself, and 100.64.0.0/10 is also
// the address range of Tailscale. Each such entry gets its own warning line.
func TestValidate_should_warn_once_for_each_loopback_or_shared_range_entry(t *testing.T) {
	tests := map[string]struct {
		cidrs []string
		want  int
	}{
		"loopback v4":       {cidrs: []string{"127.0.0.0/8"}, want: 1},
		"loopback v6":       {cidrs: []string{"::1/128"}, want: 1},
		"inside loopback":   {cidrs: []string{"127.0.0.1/32"}, want: 1},
		"shared range":      {cidrs: []string{"100.64.0.0/10"}, want: 1},
		"inside shared":     {cidrs: []string{"100.100.0.0/16"}, want: 1},
		"each entry":        {cidrs: []string{"127.0.0.0/8", "10.0.0.0/8", "100.64.0.0/16", "::1/128"}, want: 3},
		"plain private net": {cidrs: []string{"10.20.0.0/16", "fd00::/8"}, want: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := baseProd()
			c.FleetConnectionAllowedCIDRs = tt.cidrs
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			require.NoError(t, c.Validate())

			assert.Equal(t, tt.want, strings.Count(logs.String(), "entry="), logs.String())
		})
	}
}

func TestValidate_should_keep_a_platform_default_config_without_project_plugins_valid(t *testing.T) {
	c := baseProd()

	assert.Equal(t, []any{nil, 0}, []any{c.Validate(), len(c.FleetProjectPlugins)})
}
