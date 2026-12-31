package config

import (
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"slices"
	"time"
)

// maxFleetConnectionJobBudget is the largest FLEET_CONNECTION_JOB_BUDGET.
// River stops the fleet cleanup job after one minute, and the platform
// default work of the job runs first.
const maxFleetConnectionJobBudget = 45 * time.Second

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
	for _, raw := range c.FleetConnectionAllowedCIDRs {
		if _, err := netip.ParsePrefix(raw); err != nil {
			return fmt.Errorf("FLEET_CONNECTION_ALLOWED_CIDRS %q: not a CIDR such as 10.20.0.0/16", raw)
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
	return nil
}

// checkFleetConnectionFields checks the single fleet connection values. Load
// runs it with checkFields.
func (c *Config) checkFleetConnectionFields() error {
	if c.FleetConnectionJobBudget > maxFleetConnectionJobBudget {
		return fmt.Errorf("FLEET_CONNECTION_JOB_BUDGET %q: must be %s or less, because the fleet cleanup job stops after one minute", c.FleetConnectionJobBudget, maxFleetConnectionJobBudget)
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
}
