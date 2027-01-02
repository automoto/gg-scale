package main

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/config"
	migraterunner "github.com/automoto/gg-scale/internal/migrate"
)

func TestRaiseFleetConnectionsFloor(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		want []uint
	}{
		{"should_raise_the_floor_when_the_fleet_connections_are_on", config.Config{FeatureFleetEnabled: true, FleetProjectPlugins: []string{"agones"}}, []uint{migraterunner.FleetConnectionsFloor}},
		{"should_not_raise_the_floor_with_no_project_plugin", config.Config{FeatureFleetEnabled: true}, nil},
		{"should_not_raise_the_floor_with_the_fleet_switch_off", config.Config{FleetProjectPlugins: []string{"agones"}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []uint

			err := raiseFleetConnectionsFloor(&tc.cfg, func(v uint) error { got = append(got, v); return nil })

			assert.Equal(t, []any{nil, tc.want}, []any{err, got})
		})
	}
}

func TestRaiseFleetConnectionsFloor_should_return_the_error_of_the_raise(t *testing.T) {
	cfg := &config.Config{FeatureFleetEnabled: true, FleetProjectPlugins: []string{"agones"}}
	refused := errors.New("no lock")

	err := raiseFleetConnectionsFloor(cfg, func(uint) error { return refused })

	assert.ErrorIs(t, err, refused)
}
