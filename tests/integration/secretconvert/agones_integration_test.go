//go:build integration

package secretconvert_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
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
		rows, err := sqlcgen.New(tx).ListFleetConfigsToConvert(ctx, fleetConfigsToConvert(0, 100))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return err
	}))
	return ids
}

func fleetConfigsToConvert(after int64, n int32) sqlcgen.ListFleetConfigsToConvertParams {
	return sqlcgen.ListFleetConfigsToConvertParams{AfterID: after, PlainBackend: fleet.AgonesBackend, BatchSize: n}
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

func TestListFleetConfigsToConvert_should_read_only_the_plugin_fleets(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	tenantID, projectID := d.seedTenant(t, "both")
	d.seedFleet(t, tenantID, projectID, fleet.AgonesBackend, "plain-name")
	pluginID := d.seedFleet(t, tenantID, projectID, "plugin:demo", fleetToken)

	// Act
	got := d.fleetsToConvert(t, tenantID)

	// Assert
	assert.Equal(t, []int64{pluginID}, got)
}
