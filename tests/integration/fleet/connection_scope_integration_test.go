//go:build integration

package fleet_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
)

// A test of unsaved values that names a connection of another project of
// the same tenant, or of another tenant, is refused, with no plugin call and
// no stored secret used.
func TestTestChangeValues_should_refuse_a_connection_of_another_scope(t *testing.T) {
	w := startAdminWorld(t, 10)
	ctx := context.Background()
	connA1 := w.create(t, "a1conn")
	connB1, _, err := w.admin.CreateConnection(ctx, w.tenantB, exampleCreate(w.b1, "b1conn"), w.actor)
	require.NoError(t, err)
	callsBefore := len(w.calls(t))

	var errs []error
	_, err = w.admin.TestChangeValues(ctx, w.tenantA, w.a2, connA1.ID, fleet.ConnectionChange{})
	errs = append(errs, err)
	_, err = w.admin.TestChangeValues(ctx, w.tenantA, w.a1, connB1.ID, fleet.ConnectionChange{})
	errs = append(errs, err)
	_, err = w.admin.TestChangeValues(ctx, w.tenantA, w.b1, connB1.ID, fleet.ConnectionChange{})
	errs = append(errs, err)
	_, err = w.admin.TestChangeValues(ctx, w.tenantB, w.a1, connA1.ID, fleet.ConnectionChange{})
	errs = append(errs, err)
	_, err = w.admin.TestCreateValues(ctx, w.tenantA, exampleCreate(w.b1, "x"))
	errs = append(errs, err)

	refused := 0
	for _, e := range errs {
		if e != nil && !strings.Contains(e.Error(), exampleToken) {
			refused++
		}
	}
	assert.Equal(t, []any{5, callsBefore}, []any{refused, len(w.calls(t))})
}

// The move and the change are one transaction also when the move passes
// and the change is refused (a taken fleet name).
func TestUpdateFleetWithConnection_should_not_keep_the_move_when_the_change_is_refused(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, nil, nil)
	require.NoError(t, err)
	other, err := w.createFleetOn(t, nil, nil)
	require.NoError(t, err)
	taken := other.Name

	_, err = w.fleets().UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, &taken, nil, &c.ID, w.actor)

	after, getErr := w.fleets().GetByID(db.WithTenant(context.Background(), w.tenantA), f.ID)
	require.NoError(t, getErr)
	assert.Equal(t, []any{true, (*int64)(nil)}, []any{err != nil, after.ConnectionID})
}

// The move refuses a connection of another project, another tenant, or a
// deleted connection, and changes nothing.
func TestUpdateFleetWithConnection_should_refuse_a_connection_of_another_scope(t *testing.T) {
	w := startAdminWorld(t, 10)
	ctx := context.Background()
	connA2, _, err := w.admin.CreateConnection(ctx, w.tenantA, exampleCreate(w.a2, "a2conn"), w.actor)
	require.NoError(t, err)
	connB1, _, err := w.admin.CreateConnection(ctx, w.tenantB, exampleCreate(w.b1, "b1conn"), w.actor)
	require.NoError(t, err)
	gone := w.create(t, "gone")
	require.NoError(t, w.admin.DeleteConnection(ctx, w.tenantA, w.a1, gone.ID, w.actor))
	f, err := w.createFleetOn(t, nil, nil)
	require.NoError(t, err)
	name := "renamed"

	refused := 0
	for _, id := range []int64{connA2.ID, connB1.ID, gone.ID} {
		if _, err := w.fleets().UpdateFleetWithConnection(ctx, w.tenantA, w.a1, f.ID, &name, nil, &id, w.actor); err != nil {
			refused++
		}
	}

	after, getErr := w.fleets().GetByID(db.WithTenant(ctx, w.tenantA), f.ID)
	require.NoError(t, getErr)
	assert.Equal(t, []any{3, f.Name, (*int64)(nil)}, []any{refused, after.Name, after.ConnectionID})
}

// A platform default fleet for a deleted project of the tenant is refused
// by the Go check (the foreign key does not see deleted_at).
func TestCreateFleet_should_refuse_a_deleted_project(t *testing.T) {
	w := startAdminWorld(t, 5)
	w.asOwner(t, `UPDATE projects SET deleted_at = now() WHERE id = $1`, w.a2)

	_, err := w.fleets().CreateFleet(context.Background(), w.tenantA, fleet.FleetCreate{
		ProjectID: w.a2, Name: "on-deleted", Backend: "plugin:example",
	}, w.actor)

	assert.ErrorIs(t, err, fleet.ErrProjectNotFound)
}
