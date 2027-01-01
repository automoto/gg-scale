package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/config"
	"github.com/automoto/gg-scale/internal/fleet"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
	"github.com/automoto/gg-scale/internal/rbac"
)

func TestBuildFleet_should_build_no_manager_with_no_backend_and_no_project_plugin(t *testing.T) {
	cfg := &config.Config{FeatureFleetEnabled: true}

	mgr, closer, err := buildFleet(cfg, nil, nil, nil, slog.New(slog.DiscardHandler))

	assert.Equal(t, []any{true, nil, nil}, []any{mgr == nil, closer, err})
}

func TestOperatorReleaseOptions_should_pass_both_release_settings(t *testing.T) {
	cfg := &config.Config{FleetConnectionReleaseAfterFailedStops: 7, FleetReleaseCandidatesMax: 3}

	got := operatorReleaseOptions(cfg)

	assert.Equal(t, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 7, CandidatesMax: 3}, got)
}

func TestOperatorRelease_should_be_nil_with_no_fleet_manager(t *testing.T) {
	got := operatorRelease(&config.Config{}, nil, nil)

	assert.Nil(t, got)
}

type fakePluginState struct {
	manifest *fleetplugin.Manifest
	version  int
}

func (fakePluginState) Pid() int                          { return 7 }
func (fakePluginState) RestartCount() int                 { return 0 }
func (fakePluginState) TotalRestartCount() int            { return 0 }
func (f fakePluginState) Manifest() *fleetplugin.Manifest { return f.manifest }
func (f fakePluginState) ProtocolVersion() int            { return f.version }

func TestSupervisorSnapshot_should_show_the_negotiated_protocol_version(t *testing.T) {
	tests := map[string]struct {
		manifest *fleetplugin.Manifest
	}{
		"manifest names another version": {manifest: &fleetplugin.Manifest{Name: "example", ProtocolVersion: fleetplugin.ProtocolV1}},
		"no manifest":                    {manifest: nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			snap := supervisorSnapshot(fakePluginState{manifest: tt.manifest, version: fleetplugin.ProtocolV2})

			assert.Equal(t, fleetplugin.ProtocolV2, snap.ProtocolVersion)
		})
	}
}

// The plugin gets the allow-list in the form that the host checks: the
// parsed, masked prefixes of the server config, never a raw entry.
func TestFleetAllowedCIDRs_should_send_the_checked_prefixes_of_the_config(t *testing.T) {
	cfg := &config.Config{FleetConnectionAllowedCIDRs: []string{"10.1.2.3/8", "not a prefix", "fd00:ec2:0::/48"}}

	assert.Equal(t, []string{"10.0.0.0/8", "fd00:ec2::/48"}, fleetAllowedCIDRs(cfg))
}

func TestBuildFleet_should_refuse_a_start_when_a_project_plugin_does_not_start(t *testing.T) {
	cfg := &config.Config{FeatureFleetEnabled: true, FleetPluginDir: t.TempDir(), FleetProjectPlugins: []string{"missing"}}

	mgr, closer, err := buildFleet(cfg, nil, nil, denyGrants{}, slog.New(slog.DiscardHandler))

	assert.Equal(t, []any{true, io.Closer(nil), true}, []any{mgr == nil, closer, err != nil})
}

// A server with fleets never runs without a grant reader: every grant
// check would have nothing to read.
func TestBuildFleet_should_refuse_to_build_without_a_grant_reader(t *testing.T) {
	cfg := &config.Config{FeatureFleetEnabled: true, FleetBackend: "example", FleetPluginDir: t.TempDir()}

	_, _, err := buildFleet(cfg, nil, nil, nil, slog.New(slog.DiscardHandler))

	assert.ErrorContains(t, err, "no grant reader")
}

type denyGrants struct{}

func (denyGrants) FeatureEnabled(context.Context, int64, int64, rbac.Feature) (bool, error) {
	return false, nil
}

func (denyGrants) FeatureGrantedTx(context.Context, pgx.Tx, int64, int64, rbac.Feature) (bool, error) {
	return false, nil
}

func TestFleetConnectionPolicy_should_hold_the_prefixes_and_the_ports_of_the_config(t *testing.T) {
	cfg := &config.Config{FleetConnectionAllowedCIDRs: []string{"10.0.0.0/8"}, FleetConnectionAllowedPorts: []string{"8443"}}

	p := fleetConnectionPolicy(cfg)

	assert.Equal(t, []any{"10.0.0.0/8", []uint16{8443}}, []any{p.Allowed[0].String(), p.Ports})
}

// Every fleet part that reads a grant gets the reader of the server.
func TestFleetParts_should_read_the_grants_of_the_server(t *testing.T) {
	cfg := &config.Config{}
	grants := denyGrants{}

	store, fleets, opts := fleetParts(cfg, nil, nil, grants)

	assert.Equal(t, []any{grants, grants, grants}, []any{store.Grants, fleets.Grants, opts.Grants})
}

func TestFleetParts_should_take_the_start_times_of_the_config(t *testing.T) {
	cfg := &config.Config{FleetStartTimeout: 7 * time.Minute, FleetStaleStartAge: 20 * time.Minute}

	_, _, opts := fleetParts(cfg, nil, nil, denyGrants{})

	assert.Equal(t, []time.Duration{7 * time.Minute, 20 * time.Minute}, []time.Duration{opts.StartTimeout, opts.StaleStartAge})
}

func TestFleetConnectionJobs_should_take_the_job_settings_of_the_config(t *testing.T) {
	cfg := &config.Config{
		FleetConnectionJobBudget: 30 * time.Second, FleetConnectionStopsPerRun: 21, FleetConnectionProbesPerRun: 22,
		FleetConnectionJobConcurrency: 9, FleetConnectionJobCallTimeout: 4 * time.Second, FleetConnectionProbeAge: 6 * time.Minute,
		FleetConnectionResultWriteTimeout: 3 * time.Second, FleetConnectionFailureMemory: 2 * time.Hour,
	}

	o := fleetConnectionJobs(cfg, nil, denyGrants{})

	assert.Equal(t, []any{30 * time.Second, 21, 22, 9, 4 * time.Second, 6 * time.Minute, 3 * time.Second, 2 * time.Hour},
		[]any{o.Budget, o.StopsPerRun, o.ProbesPerRun, o.Workers, o.CallTimeout, o.ProbeAge, o.WriteTimeout, o.FailureMemory})
}
