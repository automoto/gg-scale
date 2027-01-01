//go:build integration

package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

func TestUpdateConnection_should_write_an_audit_row_with_keys_only(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": replacedToken}}, w.actor)
	require.NoError(t, err)

	var payload string
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT payload::text FROM platform_audit_log WHERE action = 'fleet_connection.update' AND target = $1`, itoa(c.ID)).Scan(&payload))
	assert.Equal(t, []any{true, false, false}, []any{
		containsAll(payload, `"replaced_secret_keys": ["token"]`, `"cleared_secret_keys": []`),
		containsAll(payload, replacedToken), containsAll(payload, exampleToken)})
}

// A platform default fleet (no connection) of tenant A on a project of tenant
// B, through the Go write path.
func TestCreateFleet_should_refuse_a_project_of_another_tenant_with_no_connection(t *testing.T) {
	w := startAdminWorld(t, 5)
	fleets := fleet.NewPostgresFleetStore(w.app, nil)
	fleets.Grants = w.authz

	_, err := fleets.CreateFleet(context.Background(), w.tenantA, fleet.FleetCreate{ProjectID: w.b1, Name: "x", Backend: "plugin:example"}, w.actor)

	assert.ErrorIs(t, err, fleet.ErrProjectNotFound)
}

// The other fleet writes with an id of another project or tenant, on
// platform default fleets.
func TestFleetWrites_should_refuse_a_fleet_of_another_scope(t *testing.T) {
	w := startAdminWorld(t, 5)
	ctx := context.Background()
	fleets := fleet.NewPostgresFleetStore(w.app, nil)
	fleets.Grants = w.authz
	var fleetA1, deletedA1 int64
	require.NoError(t, w.owner.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend) VALUES ($1, $2, 'fa1', 'plugin:example') RETURNING id`, w.tenantA, w.a1).Scan(&fleetA1))
	require.NoError(t, w.owner.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend, deleted_at) VALUES ($1, $2, 'fa1d', 'plugin:example', now()) RETURNING id`, w.tenantA, w.a1).Scan(&deletedA1))
	name := "renamed"
	attacks := map[string]func() error{
		"update through project a2": func() error {
			_, err := fleets.UpdateFleet(ctx, w.tenantA, w.a2, fleetA1, &name, nil, w.actor)
			return err
		},
		"update as tenant B": func() error {
			_, err := fleets.UpdateFleet(ctx, w.tenantB, w.b1, fleetA1, &name, nil, w.actor)
			return err
		},
		"delete through project a2": func() error { return fleets.DeleteFleet(ctx, w.tenantA, w.a2, fleetA1, w.actor) },
		"delete as tenant B":        func() error { return fleets.DeleteFleet(ctx, w.tenantB, w.b1, fleetA1, w.actor) },
		"restore through project a2": func() error {
			_, err := fleets.RestoreFleet(ctx, w.tenantA, w.a2, deletedA1, w.actor)
			return err
		},
		"restore as tenant B": func() error {
			_, err := fleets.RestoreFleet(ctx, w.tenantB, w.b1, deletedA1, w.actor)
			return err
		},
	}
	for name, attack := range attacks {
		t.Run(name, func(t *testing.T) {
			err := attack()
			t.Log(err)

			assert.Error(t, err)
		})
	}
}
