package config

import (
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// maxFleetConnectionJobBudget is the largest FLEET_CONNECTION_JOB_BUDGET.
// River stops the fleet cleanup job after one minute, and the platform
// default work of the job runs first.
const maxFleetConnectionJobBudget = 45 * time.Second

// privateUseRanges are the ranges that FLEET_CONNECTION_ALLOWED_CIDRS may
// open. Each entry must be inside one of them, so the allow-list never
// opens a public range or the whole address space.
var privateUseRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("::1/128"),
}

// insidePrivateUseRange reports whether all of p is inside one of
// privateUseRanges.
func insidePrivateUseRange(p netip.Prefix) bool {
	return slices.ContainsFunc(privateUseRanges, func(r netip.Prefix) bool {
		return p.Addr().Is4() == r.Addr().Is4() && p.Bits() >= r.Bits() && r.Contains(p.Addr())
	})
}

// The upper limits of the fleet connection values. A typing error must not
// open many plugin calls, clients or tests at once, or keep a call open for
// hours.
const (
	maxFleetPluginClientCacheSize      = 4096
	maxFleetConnectionMaxCallsInFlight = 64
	maxFleetConnectionTestsPerMinute   = 60
	maxFleetConnectionCallTimeout      = 2 * time.Minute
	maxFleetConnectionTestTimeout      = time.Minute
	maxFleetConnectionJobCallTimeout   = 15 * time.Second
	maxFleetConnectionJobConcurrency   = 64
	maxFleetConnectionResultWrite      = 5 * time.Second
	maxFleetConnectionFailureMemory    = 24 * time.Hour
	maxFleetConnectionForgetTimeout    = 30 * time.Second
	maxFleetPluginClientIdleTTL        = 24 * time.Hour
	maxFleetPluginManifestTimeout      = time.Minute
	maxFleetConnectionProbeAge         = 24 * time.Hour
	maxFleetReleaseAfterFailedStops    = 1000
	maxFleetReleaseCandidates          = 10000
	maxFleetStartTimeout               = 30 * time.Minute
	maxFleetStaleStartAge              = 2 * time.Hour
)

// fleetStartCleanupTime is the time of the cleanup steps after a start: a
// start with its cleanup must end before FLEET_STALE_START_AGE, after which a
// stop may release its row.
const fleetStartCleanupTime = 2 * time.Minute

// maxFleetCleanupRun is the longest connection work of one run of the fleet
// cleanup job, its budget and the writes after the end of the last part
// included. River stops the job after one minute, and the work of the
// platform default runs first.
const maxFleetCleanupRun = 50 * time.Second

// fleetPluginName is the form of a plugin name in FLEET_PROJECT_PLUGINS, the
// same as the plugin column of fleet_connections. The name is part of the
// plugin binary path, so it has no path separator and no dot.
var fleetPluginName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// checkFleetConnections checks the project connection settings that more
// than one field decides.
func (c *Config) checkFleetConnections() error {
	for i, name := range c.FleetProjectPlugins {
		if !fleetPluginName.MatchString(name) {
			return fmt.Errorf("FLEET_PROJECT_PLUGINS %q: a plugin name is lower-case letters, digits, '-' and '_', for example agones", name)
		}
		if slices.Contains(c.FleetProjectPlugins[:i], name) {
			return fmt.Errorf("FLEET_PROJECT_PLUGINS %q: the name is in the list twice", name)
		}
	}
	if err := c.checkFleetConnectionPorts(); err != nil {
		return err
	}
	for _, raw := range c.FleetConnectionAllowedCIDRs {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return fmt.Errorf("FLEET_CONNECTION_ALLOWED_CIDRS %q: not a CIDR such as 10.20.0.0/16", raw)
		}
		if !insidePrivateUseRange(p) {
			return fmt.Errorf("FLEET_CONNECTION_ALLOWED_CIDRS %q: not inside a private range (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, 127.0.0.0/8, fc00::/7, ::1/128)", raw)
		}
	}
	if len(c.FleetProjectPlugins) == 0 {
		return nil
	}
	if !c.FeatureFleetEnabled {
		return fmt.Errorf("FLEET_PROJECT_PLUGINS set while FEATURE_FLEET_ENABLED is false; enable the feature or unset FLEET_PROJECT_PLUGINS")
	}
	if c.ServerEncKey == "" {
		return fmt.Errorf("FLEET_PROJECT_PLUGINS needs SERVER_ENC_KEY (or SERVER_ENC_KEY_FILE): the credentials of a project connection are sealed under the data key")
	}
	if c.GRPCBinaryLogFilter != "" {
		return fmt.Errorf("GRPC_BINARY_LOG_FILTER is set while FLEET_PROJECT_PLUGINS is set: grpc-go would write every message to the plugins, with the credentials of each project connection, to a file; unset GRPC_BINARY_LOG_FILTER")
	}
	return nil
}

// checkFleetConnectionFields checks the single fleet connection values. Load
// runs it with checkFields.
func (c *Config) checkFleetConnectionFields() error {
	if c.FleetConnectionJobBudget > maxFleetConnectionJobBudget {
		return fmt.Errorf("FLEET_CONNECTION_JOB_BUDGET %q: must be %s or less, because the fleet cleanup job stops after one minute", c.FleetConnectionJobBudget, maxFleetConnectionJobBudget)
	}
	for _, n := range []struct {
		name     string
		val, max int
	}{
		{"FLEET_PLUGIN_CLIENT_CACHE_SIZE", c.FleetPluginClientCacheSize, maxFleetPluginClientCacheSize},
		{"FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT", c.FleetConnectionMaxCallsInFlight, maxFleetConnectionMaxCallsInFlight},
		{"FLEET_CONNECTION_TESTS_PER_MINUTE", c.FleetConnectionTestsPerMinute, maxFleetConnectionTestsPerMinute},
		{"FLEET_CONNECTION_JOB_CONCURRENCY", c.FleetConnectionJobConcurrency, maxFleetConnectionJobConcurrency},
		{"FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS", c.FleetConnectionReleaseAfterFailedStops, maxFleetReleaseAfterFailedStops},
		{"FLEET_RELEASE_CANDIDATES_MAX", c.FleetReleaseCandidatesMax, maxFleetReleaseCandidates},
	} {
		if n.val > n.max {
			return fmt.Errorf("%s %q: must be %d or less", n.name, fmt.Sprint(n.val), n.max)
		}
	}
	for _, d := range []struct {
		name     string
		val, max time.Duration
	}{
		{"FLEET_CONNECTION_CALL_TIMEOUT", c.FleetConnectionCallTimeout, maxFleetConnectionCallTimeout},
		{"FLEET_CONNECTION_TEST_TIMEOUT", c.FleetConnectionTestTimeout, maxFleetConnectionTestTimeout},
		{"FLEET_CONNECTION_JOB_CALL_TIMEOUT", c.FleetConnectionJobCallTimeout, maxFleetConnectionJobCallTimeout},
		{"FLEET_CONNECTION_RESULT_WRITE_TIMEOUT", c.FleetConnectionResultWriteTimeout, maxFleetConnectionResultWrite},
		{"FLEET_CONNECTION_FAILURE_MEMORY", c.FleetConnectionFailureMemory, maxFleetConnectionFailureMemory},
		{"FLEET_CONNECTION_FORGET_TIMEOUT", c.FleetConnectionForgetTimeout, maxFleetConnectionForgetTimeout},
		{"FLEET_PLUGIN_CLIENT_IDLE_TTL", c.FleetPluginClientIdleTTL, maxFleetPluginClientIdleTTL},
		{"FLEET_PLUGIN_MANIFEST_TIMEOUT", c.FleetPluginManifestTimeout, maxFleetPluginManifestTimeout},
		{"FLEET_CONNECTION_PROBE_AGE", c.FleetConnectionProbeAge, maxFleetConnectionProbeAge},
		{"FLEET_START_TIMEOUT", c.FleetStartTimeout, maxFleetStartTimeout},
		{"FLEET_STALE_START_AGE", c.FleetStaleStartAge, maxFleetStaleStartAge},
	} {
		if d.val > d.max {
			return fmt.Errorf("%s %q: must be %s or less", d.name, d.val, d.max)
		}
	}
	if c.FleetStartTimeout+fleetStartCleanupTime >= c.FleetStaleStartAge {
		return fmt.Errorf("FLEET_START_TIMEOUT %q: with %s for the cleanup after a start it must be below FLEET_STALE_START_AGE (%s), or a stop could release the row of a start that still runs", c.FleetStartTimeout, fleetStartCleanupTime, c.FleetStaleStartAge)
	}
	return c.checkFleetConnectionJobTimes()
}

// checkFleetConnectionJobTimes checks the times of the connection work of
// the fleet cleanup job against its budget. A budget that is not positive is
// refused for itself by checkFields.
func (c *Config) checkFleetConnectionJobTimes() error {
	budget := c.FleetConnectionJobBudget
	if budget <= 0 {
		return nil
	}
	if c.FleetConnectionJobCallTimeout > budget/3 {
		return fmt.Errorf("FLEET_CONNECTION_JOB_CALL_TIMEOUT %q: must not be above one third of FLEET_CONNECTION_JOB_BUDGET (%s), because each of the three parts of the connection work gets one third of the budget", c.FleetConnectionJobCallTimeout, budget)
	}
	// The writes after a plugin call can run past the end of a part: two of
	// them (the failed stop or the health, then the turn) take time from the
	// next part, and after the last part from the minute of the job.
	writes := 2 * c.FleetConnectionResultWriteTimeout
	if writes >= budget/3 {
		return fmt.Errorf("FLEET_CONNECTION_RESULT_WRITE_TIMEOUT %q: two of it must be below one third of FLEET_CONNECTION_JOB_BUDGET (%s), so each part keeps time for its calls", c.FleetConnectionResultWriteTimeout, budget)
	}
	if budget+writes > maxFleetCleanupRun {
		return fmt.Errorf("FLEET_CONNECTION_JOB_BUDGET %q: with two FLEET_CONNECTION_RESULT_WRITE_TIMEOUT (%s) it must be %s or less, because the fleet cleanup job stops after one minute", budget, c.FleetConnectionResultWriteTimeout, maxFleetCleanupRun)
	}
	return nil
}

// FleetConnectionAllowedPortList returns FLEET_CONNECTION_ALLOWED_PORTS as
// port numbers. Validate refuses a value that does not parse. An empty list
// (a value of only commas, or a Config not built by Load) is the default,
// 443 and 6443: never no check.
func (c *Config) FleetConnectionAllowedPortList() []uint16 {
	if len(c.FleetConnectionAllowedPorts) == 0 {
		return []uint16{443, 6443}
	}
	out := make([]uint16, 0, len(c.FleetConnectionAllowedPorts))
	for _, raw := range c.FleetConnectionAllowedPorts {
		p, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || p == 0 {
			continue
		}
		out = append(out, uint16(p))
	}
	return out
}

// maxFleetConnectionAllowedPorts is the largest number of entries of
// FLEET_CONNECTION_ALLOWED_PORTS: a short list of the API ports of clusters,
// not a range.
const maxFleetConnectionAllowedPorts = 16

func (c *Config) checkFleetConnectionPorts() error {
	if len(c.FleetConnectionAllowedPorts) > maxFleetConnectionAllowedPorts {
		return fmt.Errorf("FLEET_CONNECTION_ALLOWED_PORTS: at most %d ports", maxFleetConnectionAllowedPorts)
	}
	for i, raw := range c.FleetConnectionAllowedPorts {
		p, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || p == 0 {
			return fmt.Errorf("FLEET_CONNECTION_ALLOWED_PORTS %q: a port is a number from 1 to 65535", raw)
		}
		if slices.Contains(c.FleetConnectionAllowedPorts[:i], raw) {
			return fmt.Errorf("FLEET_CONNECTION_ALLOWED_PORTS %q: the port is in the list twice", raw)
		}
	}
	return nil
}

// FleetConnectionAllowedPrefixes returns FLEET_CONNECTION_ALLOWED_CIDRS as
// prefixes, each with its host bits cleared. Validate refuses a value that
// does not parse, so none is skipped after a successful Load.
func (c *Config) FleetConnectionAllowedPrefixes() []netip.Prefix {
	var out []netip.Prefix
	for _, raw := range c.FleetConnectionAllowedCIDRs {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			continue
		}
		out = append(out, p.Masked())
	}
	return out
}

// warnFleetConnectionCIDRs says at start which private networks every
// tenant with the fleet_connections grant can reach.
func (c *Config) warnFleetConnectionCIDRs() {
	if len(c.FleetConnectionAllowedCIDRs) == 0 {
		return
	}
	slog.Warn("FLEET_CONNECTION_ALLOWED_CIDRS opens these networks to the fleet connections of every tenant with the fleet_connections grant",
		"cidrs", c.FleetConnectionAllowedCIDRs,
		"hint", "list only the networks of the clusters that tenants own; link-local and cloud metadata addresses stay refused")
	for _, raw := range c.FleetConnectionAllowedCIDRs {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			continue
		}
		switch {
		case p.Addr().IsLoopback():
			slog.Warn("FLEET_CONNECTION_ALLOWED_CIDRS opens the services of this host (loopback) to every tenant with the fleet_connections grant",
				"entry", raw)
		case sharedAddressRange.Contains(p.Addr()):
			slog.Warn("FLEET_CONNECTION_ALLOWED_CIDRS opens part of 100.64.0.0/10, which is also the address range of Tailscale, to every tenant with the fleet_connections grant",
				"entry", raw)
		}
	}
}

// sharedAddressRange is the shared address space of carrier-grade NAT. A
// Tailscale network uses it too.
var sharedAddressRange = netip.MustParsePrefix("100.64.0.0/10")
