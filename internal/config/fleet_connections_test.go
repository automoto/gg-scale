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
	"FLEET_CONNECTION_STOPS_PER_RUN", "FLEET_CONNECTION_JOB_BUDGET",
	"FLEET_CONNECTION_FAILURE_MEMORY", "FLEET_START_TIMEOUT",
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
		[]any{[]string(nil), []string(nil), 5, 2, 30 * time.Second, 15 * time.Second, 6, 5 * time.Second, 8, 20, 20, 30 * time.Second, 256, 10 * time.Minute,
			5 * time.Minute, time.Hour, 5 * time.Minute, 10, 1000},
		[]any{cfg.FleetProjectPlugins, cfg.FleetConnectionAllowedCIDRs, cfg.FleetMaxConnectionsPerProject,
			cfg.FleetConnectionMaxCallsInFlight, cfg.FleetConnectionCallTimeout, cfg.FleetConnectionTestTimeout,
			cfg.FleetConnectionTestsPerMinute, cfg.FleetConnectionJobCallTimeout, cfg.FleetConnectionJobConcurrency,
			cfg.FleetConnectionProbesPerRun, cfg.FleetConnectionStopsPerRun, cfg.FleetConnectionJobBudget,
			cfg.FleetPluginClientCacheSize, cfg.FleetPluginClientIdleTTL,
			cfg.FleetStartTimeout, cfg.FleetConnectionFailureMemory,
			cfg.FleetConnectionProbeAge, cfg.FleetConnectionReleaseAfterFailedStops, cfg.FleetReleaseCandidatesMax})
}

// Each fleet connection value has a range:
//   - Each limit is at least one and has a plain upper value, so a typing
//     error cannot open many plugin calls, clients or tests at once, or keep
//     a call open for hours.
//   - The cleanup job has one worker that River stops after one minute, so
//     the job budget is at most 45s.
//   - Each of the three parts of the connection work gets one third of the
//     budget, so a job call timeout above one third cannot finish inside its
//     part.
//   - The writes after a plugin call (2s each) can run past the end of a
//     part and take time from the next part, so one third of the budget must
//     be above two of them.
//
// A case with no wanted error must load. exact is the whole error, parts are
// texts that the error holds.
func TestLoad_should_check_the_range_of_each_fleet_connection_value(t *testing.T) {
	budget45 := func(name, value string) map[string]string {
		return map[string]string{"FLEET_CONNECTION_JOB_BUDGET": "45s", name: value}
	}
	budget := func(budget, callTimeout string) map[string]string {
		return map[string]string{"FLEET_CONNECTION_JOB_BUDGET": budget, "FLEET_CONNECTION_JOB_CALL_TIMEOUT": callTimeout}
	}
	one := func(name, value string) map[string]string { return map[string]string{name: value} }
	positive := func(name string) string { return name + ": must be a positive integer" }
	tests := []struct {
		name  string
		env   map[string]string
		exact string
		parts []string
	}{
		{"max connections zero", one("FLEET_MAX_CONNECTIONS_PER_PROJECT", "0"), positive("FLEET_MAX_CONNECTIONS_PER_PROJECT"), nil},
		{"max calls in flight zero", one("FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT", "0"), positive("FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT"), nil},
		{"tests per minute zero", one("FLEET_CONNECTION_TESTS_PER_MINUTE", "0"), positive("FLEET_CONNECTION_TESTS_PER_MINUTE"), nil},
		{"job concurrency zero", one("FLEET_CONNECTION_JOB_CONCURRENCY", "0"), positive("FLEET_CONNECTION_JOB_CONCURRENCY"), nil},
		{"probes per run zero", one("FLEET_CONNECTION_PROBES_PER_RUN", "0"), positive("FLEET_CONNECTION_PROBES_PER_RUN"), nil},
		{"stops per run zero", one("FLEET_CONNECTION_STOPS_PER_RUN", "0"), positive("FLEET_CONNECTION_STOPS_PER_RUN"), nil},
		{"client cache size zero", one("FLEET_PLUGIN_CLIENT_CACHE_SIZE", "0"), positive("FLEET_PLUGIN_CLIENT_CACHE_SIZE"), nil},
		{"call timeout zero", one("FLEET_CONNECTION_CALL_TIMEOUT", "0s"), "", []string{"FLEET_CONNECTION_CALL_TIMEOUT"}},
		{"test timeout zero", one("FLEET_CONNECTION_TEST_TIMEOUT", "0s"), "", []string{"FLEET_CONNECTION_TEST_TIMEOUT"}},
		{"job call timeout zero", one("FLEET_CONNECTION_JOB_CALL_TIMEOUT", "0s"), "", []string{"FLEET_CONNECTION_JOB_CALL_TIMEOUT"}},
		{"job budget zero", one("FLEET_CONNECTION_JOB_BUDGET", "0s"), "", []string{"FLEET_CONNECTION_JOB_BUDGET"}},
		{"job budget zero is refused for itself", one("FLEET_CONNECTION_JOB_BUDGET", "0s"), `FLEET_CONNECTION_JOB_BUDGET "0s": must be a positive duration`, nil},
		{"client idle ttl zero", one("FLEET_PLUGIN_CLIENT_IDLE_TTL", "0s"), "", []string{"FLEET_PLUGIN_CLIENT_IDLE_TTL"}},
		{"probe age zero", one("FLEET_CONNECTION_PROBE_AGE", "0s"), "", []string{"FLEET_CONNECTION_PROBE_AGE"}},
		{"probe age of two days", one("FLEET_CONNECTION_PROBE_AGE", "48h"), "", []string{"FLEET_CONNECTION_PROBE_AGE"}},
		{"failed stops zero", one("FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS", "0"), "", []string{"FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS"}},
		{"failed stops 1001", one("FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS", "1001"), "", []string{"FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS"}},
		{"release candidates zero", one("FLEET_RELEASE_CANDIDATES_MAX", "0"), "", []string{"FLEET_RELEASE_CANDIDATES_MAX"}},
		{"release candidates 10001", one("FLEET_RELEASE_CANDIDATES_MAX", "10001"), "", []string{"FLEET_RELEASE_CANDIDATES_MAX"}},
		{"failure memory zero", one("FLEET_CONNECTION_FAILURE_MEMORY", "0s"), "", []string{"FLEET_CONNECTION_FAILURE_MEMORY"}},
		{"failure memory 25h", one("FLEET_CONNECTION_FAILURE_MEMORY", "25h"), "", []string{"FLEET_CONNECTION_FAILURE_MEMORY"}},
		{"job concurrency 65", one("FLEET_CONNECTION_JOB_CONCURRENCY", "65"), "", []string{"FLEET_CONNECTION_JOB_CONCURRENCY"}},
		{"start timeout zero", one("FLEET_START_TIMEOUT", "0s"), "", []string{"FLEET_START_TIMEOUT"}},
		{"start timeout 31m", one("FLEET_START_TIMEOUT", "31m"), "", []string{"FLEET_START_TIMEOUT"}},
		{"client cache size above 4096", budget45("FLEET_PLUGIN_CLIENT_CACHE_SIZE", "4097"), "", []string{`FLEET_PLUGIN_CLIENT_CACHE_SIZE "`, "4096 or less"}},
		{"client cache size at 4096", budget45("FLEET_PLUGIN_CLIENT_CACHE_SIZE", "4096"), "", nil},
		{"max calls in flight above 64", budget45("FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT", "65"), "", []string{`FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT "`, "64 or less"}},
		{"max calls in flight at 64", budget45("FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT", "64"), "", nil},
		{"tests per minute above 60", budget45("FLEET_CONNECTION_TESTS_PER_MINUTE", "61"), "", []string{`FLEET_CONNECTION_TESTS_PER_MINUTE "`, "60 or less"}},
		{"tests per minute at 60", budget45("FLEET_CONNECTION_TESTS_PER_MINUTE", "60"), "", nil},
		{"call timeout above 120s", budget45("FLEET_CONNECTION_CALL_TIMEOUT", "121s"), "", []string{`FLEET_CONNECTION_CALL_TIMEOUT "`, "2m0s or less"}},
		{"call timeout at 120s", budget45("FLEET_CONNECTION_CALL_TIMEOUT", "120s"), "", nil},
		{"test timeout above 60s", budget45("FLEET_CONNECTION_TEST_TIMEOUT", "61s"), "", []string{`FLEET_CONNECTION_TEST_TIMEOUT "`, "1m0s or less"}},
		{"test timeout at 60s", budget45("FLEET_CONNECTION_TEST_TIMEOUT", "60s"), "", nil},
		{"job call timeout above 15s", budget45("FLEET_CONNECTION_JOB_CALL_TIMEOUT", "16s"), "", []string{`FLEET_CONNECTION_JOB_CALL_TIMEOUT "`, "15s or less"}},
		{"job call timeout at 15s", budget45("FLEET_CONNECTION_JOB_CALL_TIMEOUT", "15s"), "", nil},
		{"client idle ttl above 24h", budget45("FLEET_PLUGIN_CLIENT_IDLE_TTL", "25h"), "", []string{`FLEET_PLUGIN_CLIENT_IDLE_TTL "`, "24h0m0s or less"}},
		{"client idle ttl at 24h", budget45("FLEET_PLUGIN_CLIENT_IDLE_TTL", "24h"), "", nil},
		{"job budget above 45s", one("FLEET_CONNECTION_JOB_BUDGET", "46s"), "", []string{"FLEET_CONNECTION_JOB_BUDGET"}},
		{"job budget at 45s", one("FLEET_CONNECTION_JOB_BUDGET", "45s"), "", nil},
		{"job call timeout above a third of the budget", budget("30s", "11s"), "", []string{"FLEET_CONNECTION_JOB_CALL_TIMEOUT"}},
		{"job call timeout at a third of the budget", budget("30s", "10s"), "", nil},
		{"budget with room for the writes", budget("30s", "2s"), "", nil},
		{"budget with just room for the writes", budget("12300ms", "2s"), "", nil},
		{"budget with no room for the writes", budget("12s", "2s"), "", []string{`FLEET_CONNECTION_JOB_BUDGET "`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fleetEnv(t)
			for name, value := range tt.env {
				t.Setenv(name, value)
			}

			_, err := config.Load()

			switch {
			case tt.exact != "":
				assert.EqualError(t, err, tt.exact)
			case tt.parts != nil:
				for _, part := range tt.parts {
					assert.ErrorContains(t, err, part)
				}
			default:
				assert.NoError(t, err)
			}
		})
	}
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
