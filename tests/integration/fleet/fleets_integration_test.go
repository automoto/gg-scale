//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/projectadmin"
)

func startMigratedDB(t *testing.T) (*db.Pool, int64, int64) {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx,
		"postgres:17",
		tcpostgres.WithDatabase("ggscale_test"),
		tcpostgres.WithUsername("ggscale"),
		tcpostgres.WithPassword("ggscale"),
		tcpostgres.BasicWaitStrategies(),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = ctr.Terminate(shutdownCtx)
	})

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	migrationsDir, err := filepath.Abs(filepath.Join("..", "..", "..", "db", "migrations"))
	require.NoError(t, err)
	r, err := migrate.New(dsn, migrationsDir)
	require.NoError(t, err)
	require.NoError(t, r.Up())
	require.NoError(t, r.Close())

	raw, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	pool := db.NewPool(raw)

	var tenantID, projectID int64
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO tenants (name) VALUES ('fleet-store-test') RETURNING id`).Scan(&tenantID))
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO projects (tenant_id, name) VALUES ($1, 'p') RETURNING id`,
		tenantID).Scan(&projectID))
	return pool, tenantID, projectID
}

// actor is a token actor: it needs no dashboard user row.
var actor = projectadmin.Actor{TokenID: 1, TokenCreatorID: 1}

func TestPostgresFleetStore_Create_then_GetByID_and_GetByName(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	store := fleet.NewPostgresFleetStore(pool, nil)
	ctx := db.WithTenant(context.Background(), tenantID)

	created, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID,
		Name:      "primary",
		Backend:   "plugin:docker",
		Config: map[string]string{
			"image": "traefik/whoami:latest",
			"port":  "80",
		},
	}, actor)
	require.NoError(t, err)
	require.NotZero(t, created.ID)
	assert.Equal(t, tenantID, created.TenantID)
	assert.Equal(t, projectID, created.ProjectID)
	assert.Equal(t, "plugin:docker", created.Backend)
	assert.Equal(t, "traefik/whoami:latest", created.Config["image"])

	got, err := store.GetByID(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, created.ID, got.ID)
	assert.Equal(t, "primary", got.Name)

	byName, err := store.GetByName(ctx, projectID, "primary")
	require.NoError(t, err)
	assert.Equal(t, created.ID, byName.ID)
}

func TestPostgresFleetStore_GetByName_returns_ErrFleetNotFound(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	store := fleet.NewPostgresFleetStore(pool, nil)
	ctx := db.WithTenant(context.Background(), tenantID)

	_, err := store.GetByName(ctx, projectID, "nope")
	require.Error(t, err)
	assert.True(t, errors.Is(err, fleet.ErrFleetNotFound))
}

func TestPostgresFleetStore_ListForProject_skips_deleted(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	store := fleet.NewPostgresFleetStore(pool, nil)
	ctx := db.WithTenant(context.Background(), tenantID)

	a, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "a", Backend: "plugin:docker",
		Config: map[string]string{"image": "x:1", "port": "80"},
	}, actor)
	require.NoError(t, err)
	_, err = fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "b", Backend: "plugin:docker",
		Config: map[string]string{"image": "y:1", "port": "81"},
	}, actor)
	require.NoError(t, err)

	require.NoError(t, fleet.NewPostgresFleetStore(pool, nil).DeleteFleet(ctx, tenantID, projectID, a.ID, actor))

	out, err := store.ListForProject(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.Equal(t, "b", out[0].Name)
}

func TestUpdateFleet_changes_config_but_not_backend(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	store := fleet.NewPostgresFleetStore(pool, nil)
	ctx := db.WithTenant(context.Background(), tenantID)

	f, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "primary", Backend: "plugin:docker",
		Config: map[string]string{"image": "x:1", "port": "80"},
	}, actor)
	require.NoError(t, err)

	name := "primary"
	_, err = fleet.NewPostgresFleetStore(pool, nil).UpdateFleet(ctx, tenantID, projectID, f.ID, &name, map[string]string{"image": "x:2", "port": "8080"}, actor)
	require.NoError(t, err)

	got, err := store.GetByID(ctx, f.ID)
	require.NoError(t, err)
	assert.Equal(t, "x:2", got.Config["image"])
	assert.Equal(t, "8080", got.Config["port"])
}

func TestPostgresFleetStore_SoftDelete_lets_same_name_recreate(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	store := fleet.NewPostgresFleetStore(pool, nil)
	ctx := db.WithTenant(context.Background(), tenantID)

	first, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "primary", Backend: "plugin:docker",
		Config: map[string]string{"image": "x:1", "port": "80"},
	}, actor)
	require.NoError(t, err)
	require.NoError(t, fleet.NewPostgresFleetStore(pool, nil).DeleteFleet(ctx, tenantID, projectID, first.ID, actor))

	// Same name should be re-usable because the unique index is partial
	// on deleted_at IS NULL.
	second, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "primary", Backend: "plugin:docker",
		Config: map[string]string{"image": "x:2", "port": "80"},
	}, actor)
	require.NoError(t, err)
	assert.NotEqual(t, first.ID, second.ID)

	// GetByName resolves to the live row, not the deleted one.
	got, err := store.GetByName(ctx, projectID, "primary")
	require.NoError(t, err)
	assert.Equal(t, second.ID, got.ID)
}

func TestCreateFleet_rejects_duplicate_active_name(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)

	_, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "primary", Backend: "plugin:docker",
		Config: map[string]string{"image": "x:1", "port": "80"},
	}, actor)
	require.NoError(t, err)

	_, err = fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "primary", Backend: "plugin:docker",
		Config: map[string]string{"image": "x:1", "port": "80"},
	}, actor)
	require.Error(t, err, "active duplicate-name insert must violate the unique index")
}

func TestPostgresFleetStore_isolated_per_tenant(t *testing.T) {
	pool, tenantA, projectA := startMigratedDB(t)

	store := fleet.NewPostgresFleetStore(pool, nil)
	ctxA := db.WithTenant(context.Background(), tenantA)
	_, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctxA, tenantA, fleet.FleetCreate{
		ProjectID: projectA, Name: "primary", Backend: "plugin:docker",
		Config: map[string]string{"image": "x", "port": "80"},
	}, actor)
	require.NoError(t, err)

	// RLS check using a tenant-scoped context that points at a different
	// tenant id: GetByName must return ErrFleetNotFound, not return tenant
	// A's row.
	ctxOther := db.WithTenant(context.Background(), tenantA+9999)
	_, err = store.GetByName(ctxOther, projectA, "primary")
	require.Error(t, err)
	assert.True(t, errors.Is(err, fleet.ErrFleetNotFound))

	// ListForProject under the wrong tenant returns nothing too.
	out, err := store.ListForProject(ctxOther, projectA)
	require.NoError(t, err)
	assert.Empty(t, out)
}

// insertLegacyAgonesFleet stores a fleet with the backend name of an earlier
// release, as a host of that release or manual SQL writes it after the
// rename of the Agones fleets.
func insertLegacyAgonesFleet(t *testing.T, pool *db.Pool, tenantID, projectID int64) int64 {
	t.Helper()
	ctx := db.WithTenant(context.Background(), tenantID)
	var id int64
	require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend, config)
			VALUES ($1, $2, 'arena', 'agones', '{"fleet_name":"arena-fleet","namespace":"games"}') RETURNING id`,
			tenantID, projectID).Scan(&id)
	}))
	return id
}

func TestUpdateFleet_should_refuse_a_config_edit_of_a_fleet_with_the_old_agones_name(t *testing.T) {
	// Arrange
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	store := fleet.NewPostgresFleetStore(pool, nil)
	id := insertLegacyAgonesFleet(t, pool, tenantID, projectID)
	name := "arena"

	// Act
	_, err := store.UpdateFleet(ctx, tenantID, projectID, id, &name, map[string]string{}, actor)

	// Assert
	got, getErr := store.GetByID(ctx, id)
	require.NoError(t, getErr)
	assert.Equal(t,
		[]any{true, map[string]string{"fleet_name": "arena-fleet", "namespace": "games"}},
		[]any{errors.Is(err, fleet.ErrLegacyAgonesBackend), got.Config})
}

func TestUpdateFleet_should_rename_a_fleet_with_the_old_agones_name_and_keep_its_config(t *testing.T) {
	// Arrange
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	store := fleet.NewPostgresFleetStore(pool, nil)
	id := insertLegacyAgonesFleet(t, pool, tenantID, projectID)
	name := "arena-2"

	// Act
	_, err := store.UpdateFleet(ctx, tenantID, projectID, id, &name, nil, actor)

	// Assert
	require.NoError(t, err)
	got, getErr := store.GetByID(ctx, id)
	require.NoError(t, getErr)
	assert.Equal(t,
		[]any{"arena-2", "agones", map[string]string{"fleet_name": "arena-fleet", "namespace": "games"}},
		[]any{got.Name, got.Backend, got.Config})
}

func TestDeleteFleet_should_delete_a_fleet_with_the_old_agones_name(t *testing.T) {
	// Arrange
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	store := fleet.NewPostgresFleetStore(pool, nil)
	id := insertLegacyAgonesFleet(t, pool, tenantID, projectID)

	// Act
	err := store.DeleteFleet(ctx, tenantID, projectID, id, actor)

	// Assert
	assert.NoError(t, err)
}

func TestUpdateFleet_should_keep_a_config_that_was_saved_during_a_rename(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	store := fleet.NewPostgresFleetStore(pool, nil)
	f, err := store.CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "primary", Backend: "plugin:docker", Config: map[string]string{"image": "x:1"},
	}, actor)
	require.NoError(t, err)
	renamed := make(chan error, 1)

	require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE fleets SET config = '{"image":"x:2"}' WHERE id = $1`, f.ID); err != nil {
			return err
		}
		go func() {
			name := "secondary"
			_, err := store.UpdateFleet(ctx, tenantID, projectID, f.ID, &name, nil, actor)
			renamed <- err
		}()
		require.Eventually(t, func() bool {
			var waiting bool
			err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted)`).Scan(&waiting)
			return err == nil && waiting
		}, 10*time.Second, 20*time.Millisecond)
		return nil
	}))
	require.NoError(t, <-renamed)

	got, err := store.GetByID(ctx, f.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"secondary", "x:2"}, []string{got.Name, got.Config["image"]})
}
