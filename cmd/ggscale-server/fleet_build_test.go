package main

import (
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/config"
)

func TestBuildFleet_should_build_no_manager_with_no_backend_and_no_project_plugin(t *testing.T) {
	cfg := &config.Config{FeatureFleetEnabled: true}

	mgr, closer, err := buildFleet(cfg, nil, nil, nil, slog.New(slog.DiscardHandler))

	assert.Equal(t, []any{true, nil, nil}, []any{mgr == nil, closer, err})
}

// The plugin gets the allow-list in the form that the host checks: the
// parsed, masked prefixes of the server config, never a raw entry.
func TestFleetAllowedCIDRs_should_send_the_checked_prefixes_of_the_config(t *testing.T) {
	cfg := &config.Config{FleetConnectionAllowedCIDRs: []string{"10.1.2.3/8", "not a prefix", "fd00:ec2:0::/48"}}

	assert.Equal(t, []string{"10.0.0.0/8", "fd00:ec2::/48"}, fleetAllowedCIDRs(cfg))
}

func TestBuildFleet_should_refuse_a_start_when_a_project_plugin_does_not_start(t *testing.T) {
	cfg := &config.Config{FeatureFleetEnabled: true, FleetPluginDir: t.TempDir(), FleetProjectPlugins: []string{"missing"}}

	mgr, closer, err := buildFleet(cfg, nil, nil, nil, slog.New(slog.DiscardHandler))

	assert.Equal(t, []any{true, io.Closer(nil), true}, []any{mgr == nil, closer, err != nil})
}
