//go:build integration

package jobs_test

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/rbac"
)

// A server on a connection needs dedicated_servers and fleet_connections:
// the removal of dedicated_servers alone stops it too.
func TestSweepConnections_should_stop_a_running_server_when_only_dedicated_servers_is_off(t *testing.T) {
	// Arrange
	w := newConnWorld(t)
	c := w.connection(t, "own")
	a := w.row(t, c, "ready", "ref-a", false)
	w.revokeFeature(t, rbac.FeatureDedicatedServers)

	// Act
	for range 2 {
		_ = w.sweep(t, jobs.FleetConnectionOptions{Connections: w.admin, Budget: 6 * time.Second, StopsPerRun: 20, ProbesPerRun: 20, Workers: 4, CallTimeout: time.Second})
	}

	// Assert
	assert.Equal(t, []any{true, 1}, []any{w.released(t, a), w.cluster.stops(c)})
}

// A start that committed through the insert of the manager (the project
// lock and both grants read in its transaction) is stopped by the next run
// after the removal of dedicated_servers.
func TestStopRevokedConnections_should_stop_a_server_whose_start_committed_before_dedicated_servers_was_removed(t *testing.T) {
	// Arrange
	w := newConnWorld(t)
	ctx := db.WithTenant(t.Context(), w.tenant)
	conn, err := w.conns.Get(ctx, w.project, w.connection(t, "own"))
	require.NoError(t, err)
	fleetID := w.scalar(t, `INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, 'live', 'plugin:fakeconn', $3) RETURNING id`, w.tenant, w.project, conn.ID)
	store := fleet.NewPostgresStore(w.pool)
	store.Grants = w.authz
	id, _, err := store.InsertPending(ctx, fleet.AllocationRequest{TenantID: w.tenant, ProjectID: w.project, FleetID: fleetID}, "plugin:fakeconn",
		&fleet.ConnectionRef{ID: conn.ID, LockedVersion: conn.LockedVersion})
	require.NoError(t, err)
	require.NoError(t, store.MarkReady(ctx, id, "ref-s", "10.0.0.1:7777"))
	w.cluster.servers[conn.ID]["ref-s"] = true
	w.revokeFeature(t, rbac.FeatureDedicatedServers)

	// Act
	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	// Assert
	assert.Equal(t, []any{true, false}, []any{w.released(t, int64(id)), w.cluster.servers[conn.ID]["ref-s"]})
}

// The stop after a grant removal covers only the servers on a connection: a
// server of the same project on the platform default keeps running.
func TestSweepConnections_should_keep_a_platform_default_server_when_dedicated_servers_is_off(t *testing.T) {
	// Arrange
	w := newConnWorld(t)
	def := &fakeCluster{servers: map[string]string{"ns/d": "d"}}
	w.manager = fleet.NewManager(fleet.NewPostgresStore(w.pool), fleet.NewPostgresFleetStore(w.pool, nil), def, fleet.ManagerOptions{
		ProjectBackends: map[string]fleet.Backend{"plugin:fakeconn": w.cluster}, Connections: w.conns, Grants: w.authz,
	})
	c := w.connection(t, "own")
	onConn := w.row(t, c, "ready", "ref-a", false)
	defFleet := w.scalar(t, `INSERT INTO fleets (tenant_id, project_id, name, backend) VALUES ($1, $2, 'default', 'fake') RETURNING id`, w.tenant, w.project)
	onDefault := w.scalar(t, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, metadata, requested_at)
		VALUES ($1, $2, $3, 'fake', 'ns/d', 'ready', '{"ggscale.dev/resolution-id": "d"}', now() - interval '1 hour') RETURNING id`, w.tenant, w.project, defFleet)
	w.revokeFeature(t, rbac.FeatureDedicatedServers)

	// Act
	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	// Assert
	assert.Equal(t,
		[]any{true, false, []string{"ns/d"}},
		[]any{w.released(t, onConn), w.released(t, onDefault), slices.Sorted(maps.Keys(def.servers))})
}
