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

func TestBuildFleet_should_refuse_a_start_when_a_project_plugin_does_not_start(t *testing.T) {
	cfg := &config.Config{FeatureFleetEnabled: true, FleetPluginDir: t.TempDir(), FleetProjectPlugins: []string{"missing"}}

	mgr, closer, err := buildFleet(cfg, nil, nil, nil, slog.New(slog.DiscardHandler))

	assert.Equal(t, []any{true, io.Closer(nil), true}, []any{mgr == nil, closer, err != nil})
}
