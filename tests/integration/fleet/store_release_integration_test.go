//go:build integration

package fleet_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
)

// A second release of a row that is released already changes nothing and
// runs no commit hook, so no caller writes a second audit row.
func TestPostgresStore_Release_should_release_a_row_once(t *testing.T) {
	// Arrange
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	store := fleet.NewPostgresStore(pool)
	tmpl, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "twice", Backend: "plugin:agones", Config: map[string]string{"fleet_name": "gs"},
	}, actor)
	require.NoError(t, err)
	id, _, err := store.InsertPending(ctx, fleet.AllocationRequest{TenantID: tenantID, ProjectID: projectID, FleetID: tmpl.ID, Region: "local"}, "plugin:agones", nil)
	require.NoError(t, err)
	require.NoError(t, store.MarkReady(ctx, id, "ns/gs-1", "203.0.113.1:7777"))
	hooks := 0
	hooked := fleet.WithCommitHook(ctx, func(context.Context, pgx.Tx, fleet.AllocationID) error {
		hooks++
		return nil
	})

	// Act
	first, firstErr := store.Release(hooked, id)
	second, secondErr := store.Release(hooked, id)

	// Assert
	assert.Equal(t, []any{true, nil, false, nil, 1}, []any{first, firstErr, second, secondErr, hooks})
}
