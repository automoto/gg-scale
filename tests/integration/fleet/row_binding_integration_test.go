//go:build integration

package fleet_test

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

func testDataCipher(t *testing.T) *secretseal.Cipher {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	c, err := secretseal.NewDataCipher(key)
	require.NoError(t, err)
	return c
}

func createNamedPluginFleet(t *testing.T, ctx context.Context, store *fleet.PostgresFleetStore, tenantID, projectID int64, name, token string) *fleet.Fleet {
	t.Helper()
	f, err := store.CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: name, Backend: "plugin:x",
		Config: map[string]string{"api_token": token},
	}, actor)
	require.NoError(t, err)
	return f
}

// copyConfig writes the stored config of one fleet into another, as a person
// with write access to the database could.
func copyConfig(t *testing.T, ctx context.Context, pool *db.Pool, from, to int64) {
	t.Helper()
	require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE fleets SET config = (SELECT config FROM fleets WHERE id = $1) WHERE id = $2`, from, to)
		return err
	}))
}

// allocateOn asks the manager for a server of a fleet. It returns the config
// that the plugin got (nil when the plugin was not called) and the error.
func allocateOn(t *testing.T, ctx context.Context, pool *db.Pool, c *secretseal.Cipher, tenantID, projectID, fleetID int64) (map[string]string, error) {
	t.Helper()
	backend := &recordingBackend{fakeBackend: fakeBackend{name: "plugin:x"}}
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleet.NewPostgresFleetStore(pool, c), backend, fleet.ManagerOptions{
		Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{},
	})
	_, err := mgr.Allocate(ctx, fleet.AllocationRequest{
		TenantID: tenantID, ProjectID: projectID, FleetID: fleetID, Region: "local", Capacity: 1,
	})
	return backend.got, err
}

// Two fleets of one project have the same config key. The stored value of
// fleet A, copied into fleet B by SQL, does not open in fleet B: fleet B
// reads it as a value that does not open, and the plugin gets nothing. Fleet
// A still works.
func TestFleetStore_should_not_open_a_value_copied_from_another_fleet_of_the_project(t *testing.T) {
	// Arrange
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	c := testDataCipher(t)
	store := fleet.NewPostgresFleetStore(pool, c)
	a := createNamedPluginFleet(t, ctx, store, tenantID, projectID, "fleet-a", "tok-OF-FLEET-A")
	b := createNamedPluginFleet(t, ctx, store, tenantID, projectID, "fleet-b", "tok-OF-FLEET-B")
	copyConfig(t, ctx, pool, a.ID, b.ID)

	// Act
	gotB, err := store.GetByID(ctx, b.ID)
	require.NoError(t, err)
	_, openErr := gotB.OpenedConfig(ctx)
	pluginGotB, allocErrB := allocateOn(t, ctx, pool, c, tenantID, projectID, b.ID)
	pluginGotA, allocErrA := allocateOn(t, ctx, pool, c, tenantID, projectID, a.ID)

	// Assert
	assert.Equal(t,
		[]any{"", true, true, map[string]string(nil), nil, "tok-OF-FLEET-A"},
		[]any{
			gotB.Config["api_token"],
			errors.Is(openErr, fleet.ErrConfigNotOpened),
			errors.Is(allocErrB, fleet.ErrConfigNotOpened),
			pluginGotB,
			allocErrA,
			pluginGotA["api_token"],
		})
}

// A rename keeps the stored values, an edit seals new values, and a restore
// keeps the id: in each case the values open for the same row.
func TestFleetStore_should_open_the_values_after_a_rename_an_edit_and_a_restore(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	c := testDataCipher(t)
	store := fleet.NewPostgresFleetStore(pool, c)
	tests := []struct {
		name   string
		change func(t *testing.T, id int64)
		want   string
	}{
		{"rename", func(t *testing.T, id int64) {
			name := "renamed"
			_, err := store.UpdateFleet(ctx, tenantID, projectID, id, &name, nil, actor)
			require.NoError(t, err)
		}, sealMarker},
		{"edit", func(t *testing.T, id int64) {
			_, err := store.UpdateFleet(ctx, tenantID, projectID, id, nil, map[string]string{"api_token": "tok-EDITED"}, actor)
			require.NoError(t, err)
		}, "tok-EDITED"},
		{"restore", func(t *testing.T, id int64) {
			require.NoError(t, store.DeleteFleet(ctx, tenantID, projectID, id, actor))
			_, err := store.RestoreFleet(ctx, tenantID, projectID, id, actor)
			require.NoError(t, err)
		}, sealMarker},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			f := createNamedPluginFleet(t, ctx, store, tenantID, projectID, "fleet-"+tt.name, sealMarker)

			// Act
			tt.change(t, f.ID)

			// Assert
			got, err := store.GetByID(ctx, f.ID)
			require.NoError(t, err)
			opened, err := got.OpenedConfig(ctx)
			require.NoError(t, err)
			assert.Equal(t, tt.want, opened["api_token"])
		})
	}
}
