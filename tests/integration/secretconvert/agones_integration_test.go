//go:build integration

package secretconvert_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

// conversionTenants is the list of tenants that secret_conversion_tenants
// returns to the app role.
func (d *testDB) conversionTenants(t *testing.T) []int64 {
	t.Helper()
	ctx := context.Background()
	var ids []int64
	require.NoError(t, d.app.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var err error
		ids, err = sqlcgen.New(tx).ListSecretConversionTenants(ctx, sqlcgen.ListSecretConversionTenantsParams{AfterID: 0, BatchSize: 100})
		return err
	}))
	return ids
}

// fleetsToConvert is the list of fleet ids of a tenant that the conversion
// reads.
func (d *testDB) fleetsToConvert(t *testing.T, tenantID int64) []int64 {
	t.Helper()
	ctx := db.WithTenant(context.Background(), tenantID)
	var ids []int64
	require.NoError(t, d.app.Q(ctx, func(tx pgx.Tx) error {
		rows, err := sqlcgen.New(tx).ListFleetConfigsToConvert(ctx, sqlcgen.ListFleetConfigsToConvertParams{AfterID: 0, BatchSize: 100})
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return err
	}))
	return ids
}

// seedLeftoverAgonesRows adds fleets with the old Agones backend name, as a
// host of an older release, or manual SQL, writes them after the rename.
func (d *testDB) seedLeftoverAgonesRows(t *testing.T, tenantID, projectID int64) []int64 {
	t.Helper()
	return []int64{
		d.seedFleet(t, tenantID, projectID, "agones", "plain-name"),
		d.seedFleet(t, tenantID, projectID, "agones", "ggseal1:x"),
		d.seedFleet(t, tenantID, projectID, "agones", "ggseal2:x"),
	}
}

func (d *testDB) fleetConfigs(t *testing.T, ids []int64) []string {
	t.Helper()
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, d.fleetConfig(t, id))
	}
	return out
}

func TestLoad_should_not_change_a_leftover_agones_row(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "leftover")
	ids := d.seedLeftoverAgonesRows(t, tenantID, projectID)
	before := d.fleetConfigs(t, ids)

	// Act
	_, _, err := d.load(t, d.app, secretconvert.Settings{})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, before, d.fleetConfigs(t, ids))
}

func TestConversionTenants_should_not_list_a_tenant_with_only_leftover_agones_rows(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "leftover")
	d.seedLeftoverAgonesRows(t, tenantID, projectID)

	// Act
	got := d.conversionTenants(t)

	// Assert
	assert.Empty(t, got)
}

// agonesRecorder is a recorder that runs as the Agones plugin backend.
type agonesRecorder struct{ *configRecorder }

func (agonesRecorder) Name() string { return fleet.AgonesBackend }

func TestManagerAllocate_should_refuse_a_leftover_agones_row(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "leftover")
	ids := d.seedLeftoverAgonesRows(t, tenantID, projectID)
	_, cred, err := d.load(t, d.app, secretconvert.Settings{})
	require.NoError(t, err)
	backend := agonesRecorder{&configRecorder{}}
	mgr := fleet.NewManager(fleet.NewPostgresStore(d.app), fleet.NewPostgresFleetStore(d.app, cred), backend, fleet.ManagerOptions{Grants: testgrants.Allow{}})

	// Act
	var refused []bool
	for _, id := range ids {
		_, err := mgr.Allocate(db.WithTenant(context.Background(), tenantID), fleet.AllocationRequest{
			TenantID: tenantID, ProjectID: projectID, FleetID: id, Region: "local", Capacity: 1,
		})
		refused = append(refused, errors.Is(err, fleet.ErrFleetBackendMismatch))
	}

	// Assert
	assert.Equal(t, []any{[]bool{true, true, true}, true}, []any{refused, backend.got == nil})
}

func TestConversionTenants_should_not_list_a_tenant_with_only_agones_fleets(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "agones-only")
	d.seedFleet(t, tenantID, projectID, fleet.AgonesBackend, "plain-name")
	d.seedFleet(t, tenantID, projectID, fleet.AgonesBackend, "ggseal1:typed")

	// Act
	got := d.conversionTenants(t)

	// Assert
	assert.Empty(t, got)
}

func TestConversionTenants_should_list_a_tenant_with_a_plugin_value_to_convert(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "plugin")
	d.seedFleet(t, tenantID, projectID, fleet.AgonesBackend, "plain-name")
	d.seedFleet(t, tenantID, projectID, "plugin:demo", fleetToken)

	// Act
	got := d.conversionTenants(t)

	// Assert
	assert.Equal(t, []int64{tenantID}, got)
}

func TestPostgresFleetStore_should_store_an_agones_config_plain_with_the_data_key(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "agones-write")
	_, cred, err := d.load(t, d.app, secretconvert.Settings{})
	require.NoError(t, err)
	store := fleet.NewPostgresFleetStore(d.app, cred)
	ctx := db.WithTenant(context.Background(), tenantID)
	actor := projectadmin.Actor{TokenID: 1, TokenCreatorID: 1}
	created, err := store.CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "doomerang", Backend: fleet.AgonesBackend, Config: map[string]string{"fleet_name": "doomerang"},
	}, actor)
	require.NoError(t, err)
	afterCreate := d.fleetConfig(t, created.ID)

	// Act
	_, err = store.UpdateFleet(ctx, tenantID, projectID, created.ID, nil, map[string]string{"fleet_name": "other"}, actor)
	require.NoError(t, err)
	afterEdit := d.fleetConfig(t, created.ID)
	name := "renamed"
	_, err = store.UpdateFleet(ctx, tenantID, projectID, created.ID, &name, nil, actor)
	require.NoError(t, err)

	// Assert
	assert.Equal(t,
		[]string{`{"fleet_name": "doomerang"}`, `{"fleet_name": "other"}`, `{"fleet_name": "other"}`},
		[]string{afterCreate, afterEdit, d.fleetConfig(t, created.ID)})
}

func TestListFleetConfigsToConvert_should_read_only_the_plugin_fleets(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "both")
	d.seedFleet(t, tenantID, projectID, fleet.AgonesBackend, "plain-name")
	d.seedLeftoverAgonesRows(t, tenantID, projectID)
	pluginID := d.seedFleet(t, tenantID, projectID, "plugin:demo", fleetToken)

	// Act
	got := d.fleetsToConvert(t, tenantID)

	// Assert
	assert.Equal(t, []int64{pluginID}, got)
}
