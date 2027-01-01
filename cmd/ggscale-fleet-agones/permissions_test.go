package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/fleet/agones"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

// The server keeps its own copy of the permission names that the Agones
// connection test may report, keyed by the name that the plugin answers. The
// server does not import the Agones package, so this package, which imports
// both, checks that the two lists are the same.
func TestPermissions_should_equal_the_host_list_of_the_name_that_the_plugin_answers(t *testing.T) {
	name := (&agones.Backend{}).Name()

	assert.Equal(t, []any{fleet.AgonesBackend, agones.PermissionNames()}, []any{name, fleetplugin.KnownPermissions(name)})
}
