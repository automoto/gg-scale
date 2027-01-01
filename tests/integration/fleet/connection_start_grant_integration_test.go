//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/rbac"
)

// fleetOn inserts a fleet on the connection as the migration role.
func (w adminWorld) fleetOn(t *testing.T, connID int64, name string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, $3, 'plugin:example', $4) RETURNING id`,
		w.tenantA, w.a1, name, connID).Scan(&id))
	return id
}

func (w adminWorld) rows(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT count(*) FROM game_server_allocations WHERE project_id = $1`, w.a1).Scan(&n))
	return n
}

// A start with the dedicated_servers grant off is refused before any plugin
// call, also on a connection whose fleet_connections grant is on.
func TestAllocate_should_refuse_a_start_on_a_connection_with_dedicated_servers_off(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	fleetID := w.fleetOn(t, c.ID, "fds")
	w.asOwner(t, `UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'dedicated_servers'`, w.tenantA)
	callsBefore := len(w.calls(t))

	_, err := w.allocate(t, w.tenantA, w.a1, fleetID)

	assert.Equal(t, []any{true, callsBefore}, []any{errors.Is(err, fleet.ErrFeatureRevoked), len(w.calls(t))})
}

// The cache still says on: the second read of the start, in the insert
// transaction, reads the grant with no cache and refuses the start.
func TestAllocate_should_refuse_a_start_on_a_connection_when_the_cache_still_has_dedicated_servers(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	fleetID := w.fleetOn(t, c.ID, "fds")
	on, err := w.authz.FeatureEnabled(context.Background(), w.tenantA, w.a1, rbac.FeatureDedicatedServers)
	require.NoError(t, err)
	require.True(t, on)
	w.asOwner(t, `UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'dedicated_servers'`, w.tenantA)
	callsBefore := len(w.calls(t))

	_, err = w.allocate(t, w.tenantA, w.a1, fleetID)

	assert.Equal(t, []any{true, callsBefore, 0}, []any{errors.Is(err, fleet.ErrFeatureRevoked), len(w.calls(t)), w.rows(t)})
}
