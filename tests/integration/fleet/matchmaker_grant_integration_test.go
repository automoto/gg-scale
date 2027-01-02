//go:build integration

package fleet_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/rbac"
)

// countingBackend counts its server starts.
type countingBackend struct {
	fakeBackend
	starts atomic.Int64
}

func (b *countingBackend) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	b.starts.Add(1)
	return b.fakeBackend.Allocate(ctx, conn, req)
}

// matchmakerStart runs one matchmaker tick for a fleet ticket of a platform
// default fleet, with the backend grant row on or off, and returns the number
// of server starts.
func matchmakerStart(t *testing.T, backendGrant bool) int64 {
	t.Helper()
	d := startConnectionsDB(t)
	authz, err := rbac.NewAuthorizerWithOptions(d.app, rbac.Options{FeatureGrantCacheTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(authz.Close)
	d.asOwner(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, 'fleet_plugin_backend', $2, 'set by the test')`, d.tenantA, backendGrant)
	d.asOwner(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, 'dedicated_servers', true, 'set by the test')`, d.tenantA)
	var fleetID int64
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend) VALUES ($1, $2, 'platform', 'plugin:agones') RETURNING id`, d.tenantA, d.a1).Scan(&fleetID))
	store := fleet.NewPostgresStore(d.app)
	store.Grants = authz
	be := &countingBackend{fakeBackend: fakeBackend{name: "plugin:agones"}}
	mgr := fleet.NewManager(store, fleet.NewPostgresFleetStore(d.app, nil), be, fleet.ManagerOptions{Grants: authz, Clock: func(int) time.Duration { return 0 }})
	q := matchmaker.NewMemQueue()
	_, err = q.Enqueue(db.WithTenant(context.Background(), d.tenantA), matchmaker.EnqueueRequest{
		TenantID: d.tenantA, ProjectID: d.a1, FleetID: fleetID, PlayerID: 42, Region: "local", GameMode: "1v1",
	})
	require.NoError(t, err)

	require.NoError(t, matchmaker.NewWorker(q, mgr, nil, matchmaker.WorkerConfig{MaxAttempts: 1}).Tick(context.Background()))

	return be.starts.Load()
}

func TestMatchmaker_should_start_no_server_when_the_backend_grant_is_off(t *testing.T) {
	assert.Equal(t, int64(0), matchmakerStart(t, false))
}

func TestMatchmaker_should_start_a_server_when_the_backend_grant_is_on(t *testing.T) {
	assert.Equal(t, int64(1), matchmakerStart(t, true))
}
