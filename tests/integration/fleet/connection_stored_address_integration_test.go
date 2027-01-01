//go:build integration

package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// This test records what a start does today on a connection whose stored
// address the host does not allow (the metadata address). The host checks no
// address at a start, and the example plugin has no address check of its
// own: the start runs and its row is live.
func TestManager_records_today_a_start_on_a_stored_address_that_is_not_allowed_with_the_example_plugin(t *testing.T) {
	// Arrange
	w := startExampleWorld(t)
	c, err := w.conns.Create(context.Background(), w.tenantA, fleet.ConnectionCreate{
		ProjectID: w.a1, Name: "metadata", Plugin: "example",
		Settings: map[string]string{"api_url": "https://169.254.169.254"},
		Secrets:  fleet.Secrets{"token": exampleToken},
	})
	require.NoError(t, err)
	var fleetID int64
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, 'fleet-metadata', 'plugin:example', $3) RETURNING id`,
		w.tenantA, w.a1, c.ID).Scan(&fleetID))

	// Act
	alloc, err := w.allocate(t, w.tenantA, w.a1, fleetID)

	// Assert
	require.NoError(t, err)
	t.Logf("start on a stored metadata address with the example plugin: status %s, plugin calls %v", alloc.Status, w.calls(t))
	assert.Equal(t,
		[]any{fleet.StatusReady, []exampleCall{{"allocate", c.ID}}, c.ID},
		[]any{alloc.Status, w.calls(t), *w.rowConnection(t, alloc.ID)})
}
