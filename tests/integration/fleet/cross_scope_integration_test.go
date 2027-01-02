//go:build integration

package fleet_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
)

// Each entry point that takes a project, connection, fleet or allocation id
// from a caller is called with an id of another tenant and with an id of
// another project of the same tenant. Each call must fail and change no row.
func TestCrossScope_entry_points_should_refuse_ids_of_another_scope(t *testing.T) {
	w := startAdminWorld(t, 10)
	ctx := context.Background()
	connA1 := w.create(t, "a1conn")
	connA2, _, err := w.admin.CreateConnection(ctx, w.tenantA, exampleCreate(w.a2, "a2conn"), w.actor)
	require.NoError(t, err)
	connB1, _, err := w.admin.CreateConnection(ctx, w.tenantB, exampleCreate(w.b1, "b1conn"), w.actor)
	require.NoError(t, err)
	var fleetA1, fleetB1 int64
	require.NoError(t, w.owner.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, 'fa1', 'plugin:example', $3) RETURNING id`, w.tenantA, w.a1, connA1.ID).Scan(&fleetA1))
	require.NoError(t, w.owner.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, 'fb1', 'plugin:example', $3) RETURNING id`, w.tenantB, w.b1, connB1.ID).Scan(&fleetB1))
	alloc, err := w.allocate(t, w.tenantA, w.a1, fleetA1)
	require.NoError(t, err)
	fleets := fleet.NewPostgresFleetStore(w.app, nil)
	fleets.Grants = w.authz
	var adminID int64
	require.NoError(t, w.owner.QueryRow(ctx,
		`INSERT INTO control_panel_users (email, email_verified_at, is_platform_admin) VALUES ('op@example.test', now(), true) RETURNING id`).Scan(&adminID))
	release := fleet.NewOperatorRelease(w.app, w.mgr, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	ctxA := db.WithTenant(ctx, w.tenantA)
	ctxB := db.WithTenant(ctx, w.tenantB)
	name := "renamed"
	snapshot := func() string {
		var s string
		require.NoError(t, w.owner.QueryRow(ctx, `SELECT
			(SELECT string_agg(id || ':' || project_id || ':' || name || ':' || version || ':' || coalesce(health_class, '-') || ':' || (deleted_at IS NULL), ',' ORDER BY id) FROM fleet_connections) || '|' ||
			(SELECT string_agg(id || ':' || project_id || ':' || coalesce(connection_id::text, '-'), ',' ORDER BY id) FROM fleets) || '|' ||
			(SELECT string_agg(id || ':' || project_id || ':' || status || ':' || (released_at IS NULL), ',' ORDER BY id) FROM game_server_allocations)`).Scan(&s))
		return s
	}
	before := snapshot()
	callsBefore := len(w.calls(t))

	attacks := map[string]func() error{
		"create connection for project of other tenant": func() error {
			_, _, err := w.admin.CreateConnection(ctx, w.tenantA, exampleCreate(w.b1, "x"), w.actor)
			return err
		},
		"create connection as other tenant for project a1": func() error {
			_, _, err := w.admin.CreateConnection(ctx, w.tenantB, exampleCreate(w.a1, "x"), w.actor)
			return err
		},
		"update a1 connection through project a2": func() error {
			_, _, err := w.admin.UpdateConnection(ctx, w.tenantA, w.a2, connA1.ID, connA1.Version, fleet.ConnectionChange{Name: &name}, w.actor)
			return err
		},
		"update a1 connection as other tenant": func() error {
			_, _, err := w.admin.UpdateConnection(ctx, w.tenantB, w.b1, connA1.ID, connA1.Version, fleet.ConnectionChange{Name: &name}, w.actor)
			return err
		},
		"update b1 connection as tenant A": func() error {
			_, _, err := w.admin.UpdateConnection(ctx, w.tenantA, w.b1, connB1.ID, connB1.Version, fleet.ConnectionChange{Name: &name}, w.actor)
			return err
		},
		"delete a2 connection through project a1": func() error {
			return w.admin.DeleteConnection(ctx, w.tenantA, w.a1, connA2.ID, w.actor)
		},
		"delete a2 connection as other tenant": func() error {
			return w.admin.DeleteConnection(ctx, w.tenantB, w.b1, connA2.ID, w.actor)
		},
		"test a1 connection through project a2": func() error {
			_, err := w.admin.TestSavedConnection(ctx, w.tenantA, w.a2, connA1.ID)
			return err
		},
		"test a1 connection as other tenant": func() error {
			_, err := w.admin.TestSavedConnection(ctx, w.tenantB, w.b1, connA1.ID)
			return err
		},
		"get a1 connection through project a2": func() error {
			_, err := w.admin.Get(ctx, w.tenantA, w.a2, connA1.ID)
			return err
		},
		"get a1 connection as other tenant": func() error {
			_, err := w.admin.Get(ctx, w.tenantB, w.a1, connA1.ID)
			return err
		},
		"list a1 as other tenant is empty": func() error {
			l, err := w.admin.List(ctx, w.tenantB, w.a1)
			if err == nil && len(l) == 0 {
				return fleet.ErrConnectionNotFound
			}
			return err
		},
		"create fleet in a2 on a1 connection": func() error {
			_, err := fleets.CreateFleet(ctx, w.tenantA, fleet.FleetCreate{ProjectID: w.a2, Name: "x1", Backend: "plugin:example", ConnectionID: &connA1.ID}, w.actor)
			return err
		},
		"create fleet in a1 on b1 connection": func() error {
			_, err := fleets.CreateFleet(ctx, w.tenantA, fleet.FleetCreate{ProjectID: w.a1, Name: "x2", Backend: "plugin:example", ConnectionID: &connB1.ID}, w.actor)
			return err
		},
		"create fleet as B in b1 on a1 connection": func() error {
			_, err := fleets.CreateFleet(ctx, w.tenantB, fleet.FleetCreate{ProjectID: w.b1, Name: "x3", Backend: "plugin:example", ConnectionID: &connA1.ID}, w.actor)
			return err
		},
		"move a1 fleet to a2 connection": func() error {
			_, err := fleets.UpdateFleetWithConnection(ctx, w.tenantA, w.a1, fleetA1, nil, nil, &connA2.ID, w.actor)
			return err
		},
		"move a1 fleet to b1 connection": func() error {
			_, err := fleets.UpdateFleetWithConnection(ctx, w.tenantA, w.a1, fleetA1, nil, nil, &connB1.ID, w.actor)
			return err
		},
		"move b1 fleet to a1 connection as B": func() error {
			_, err := fleets.UpdateFleetWithConnection(ctx, w.tenantB, w.b1, fleetB1, nil, nil, &connA1.ID, w.actor)
			return err
		},
		"move a1 fleet through project a2": func() error {
			_, err := fleets.UpdateFleetWithConnection(ctx, w.tenantA, w.a2, fleetA1, nil, nil, &connA2.ID, w.actor)
			return err
		},
		"allocate a1 fleet for project a2": func() error {
			_, err := w.allocate(t, w.tenantA, w.a2, fleetA1)
			return err
		},
		"allocate a1 fleet as other tenant": func() error {
			_, err := w.allocate(t, w.tenantB, w.b1, fleetA1)
			return err
		},
		"allocate with tenant A context and tenant B in the request": func() error {
			_, err := w.mgr.Allocate(ctxA, fleet.AllocationRequest{TenantID: w.tenantB, ProjectID: w.a1, FleetID: fleetA1, Region: "local", Capacity: 1})
			return err
		},
		"deallocate a1 row through project a2": func() error {
			_, err := fleet.DeallocateServer(ctx, w.mgr, w.tenantA, w.a2, alloc.ID, w.actor)
			return err
		},
		"deallocate a1 row as other tenant": func() error {
			_, err := fleet.DeallocateServer(ctx, w.mgr, w.tenantB, w.b1, alloc.ID, w.actor)
			return err
		},
		"manager deallocate a1 row as other tenant": func() error {
			return w.mgr.Deallocate(ctxB, alloc.ID)
		},
		"server status of a1 row as other tenant": func() error {
			_, err := w.mgr.ServerStatus(ctxB, alloc.ID)
			return err
		},
		"stop row server of a1 row as other tenant": func() error {
			return w.mgr.StopRowServer(ctxB, alloc.ID, alloc.BackendRef)
		},
		"watch a1 row as other tenant": func() error {
			_, err := w.mgr.Watch(ctxB, alloc.ID)
			return err
		},
		"list servers of a1 connection through project a2": func() error {
			_, err := w.mgr.ConnectionServers(ctxA, w.a2, connA1.ID)
			return err
		},
		"list servers of a1 connection as other tenant": func() error {
			_, err := w.mgr.ConnectionServers(ctxB, w.a1, connA1.ID)
			return err
		},
		"operator release of a1 row under tenant B": func() error {
			_, err := release.Release(ctx, w.tenantB, alloc.ID, projectadmin.Actor{UserID: adminID})
			return err
		},
	}
	for name, attack := range attacks {
		t.Run(name, func(t *testing.T) {
			err := attack()

			assert.Error(t, err)
		})
	}
	t.Run("probe of a1 connection through project a2 stores no health", func(t *testing.T) {
		_ = w.admin.ProbeConnection(ctx, w.tenantA, w.a2, connA1.ID, 5*time.Second)
		_ = w.admin.ProbeConnection(ctx, w.tenantB, w.b1, connA1.ID, 5*time.Second)
	})

	t.Run("no row changed and no plugin call", func(t *testing.T) {
		assert.Equal(t, []any{before, callsBefore}, []any{snapshot(), len(w.calls(t))})
	})
}

// With no Go check, the schema must still refuse a row that ties a project,
// a connection and a tenant of different scopes.
func TestCrossScope_schema_should_refuse_mixed_scope_rows(t *testing.T) {
	w := startAdminWorld(t, 10)
	ctx := context.Background()
	connA1 := w.create(t, "a1conn")
	connA2, _, err := w.admin.CreateConnection(ctx, w.tenantA, exampleCreate(w.a2, "a2conn"), w.actor)
	require.NoError(t, err)
	var fleetA1, fleetA1Default, fleetB1Default, allocA1 int64
	require.NoError(t, w.owner.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, 'fa1', 'plugin:example', $3) RETURNING id`, w.tenantA, w.a1, connA1.ID).Scan(&fleetA1))
	require.NoError(t, w.owner.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend) VALUES ($1, $2, 'fa1d', 'plugin:example') RETURNING id`, w.tenantA, w.a1).Scan(&fleetA1Default))
	require.NoError(t, w.owner.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend) VALUES ($1, $2, 'fb1d', 'plugin:example') RETURNING id`, w.tenantB, w.b1).Scan(&fleetB1Default))
	require.NoError(t, w.owner.QueryRow(ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, connection_id) VALUES ($1, $2, $3, 'plugin:example', 'r', 'ready', $4) RETURNING id`, w.tenantA, w.a1, fleetA1, connA1.ID).Scan(&allocA1))

	refused := map[string]func(ctx context.Context, tx pgx.Tx) error{
		"connection of tenant A on project of tenant B": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO fleet_connections (id, tenant_id, project_id, name, plugin) VALUES (nextval('fleet_connections_id_seq'), $1, $2, 'x', 'example')`, w.tenantA, w.b1)
			return err
		},
		"fleet of a2 on a1 connection": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO fleets (id, tenant_id, project_id, name, backend, connection_id) VALUES (nextval('fleets_id_seq'), $1, $2, 'x', 'plugin:example', $3)`, w.tenantA, w.a2, connA1.ID)
			return err
		},
		"move a1 fleet to a2 connection": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE fleets SET connection_id = $1 WHERE id = $2`, connA2.ID, fleetA1)
			return err
		},
		"row of a2 on a1 connection": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status, connection_id) VALUES ($1, $2, $3, 'plugin:example', 'pending', $4)`, w.tenantA, w.a2, fleetA1, connA1.ID)
			return err
		},
		"move a1 row to project a2": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE game_server_allocations SET project_id = $1 WHERE id = $2`, w.a2, allocA1)
			return err
		},
		"move a1 connection with a row to project a2": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE fleet_connections SET project_id = $1 WHERE id = $2`, w.a2, connA1.ID)
			return err
		},
		"row on a1 connection with b1 project": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status, connection_id) VALUES ($1, $2, $3, 'plugin:example', 'pending', $4)`, w.tenantA, w.b1, fleetA1, connA1.ID)
			return err
		},
		// The platform default rows (no connection) carry the tenant in a key
		// to projects too.
		"platform fleet of tenant A on project of tenant B": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO fleets (id, tenant_id, project_id, name, backend) VALUES (nextval('fleets_id_seq'), $1, $2, 'x', 'plugin:example')`, w.tenantA, w.b1)
			return err
		},
		"platform row of tenant A on project of tenant B": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status) VALUES ($1, $2, $3, 'plugin:example', 'pending')`, w.tenantA, w.b1, fleetA1Default)
			return err
		},
		"move a platform fleet to a project of tenant B": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE fleets SET project_id = $1 WHERE id = $2`, w.b1, fleetA1Default)
			return err
		},
		"move a2 connection with no row to a project of tenant B": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE fleet_connections SET project_id = $1 WHERE id = $2`, w.b1, connA2.ID)
			return err
		},
	}
	for name, stmt := range refused {
		t.Run("refused: "+name, func(t *testing.T) {
			assert.Error(t, w.appTx(t, w.tenantA, stmt))
		})
	}

	// Foreign key checks skip row level security: written by tenant B with its
	// own tenant id, only the keys refuse a row on a connection of tenant A.
	refusedForB := map[string]func(ctx context.Context, tx pgx.Tx) error{
		"fleet of tenant B on the connection of tenant A": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO fleets (id, tenant_id, project_id, name, backend, connection_id) VALUES (nextval('fleets_id_seq'), $1, $2, 'x', 'plugin:example', $3)`, w.tenantB, w.b1, connA1.ID)
			return err
		},
		"fleet of tenant B with project a1 on the connection of tenant A": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO fleets (id, tenant_id, project_id, name, backend, connection_id) VALUES (nextval('fleets_id_seq'), $1, $2, 'x', 'plugin:example', $3)`, w.tenantB, w.a1, connA1.ID)
			return err
		},
		"row of tenant B on the connection of tenant A": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status, connection_id) VALUES ($1, $2, $3, 'plugin:example', 'ready', $4)`, w.tenantB, w.b1, fleetB1Default, connA1.ID)
			return err
		},
		"row of tenant B with project a1 on the connection of tenant A": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status, connection_id) VALUES ($1, $2, $3, 'plugin:example', 'ready', $4)`, w.tenantB, w.a1, fleetA1, connA1.ID)
			return err
		},
	}
	for name, stmt := range refusedForB {
		t.Run("refused for tenant B: "+name, func(t *testing.T) {
			assert.ErrorContains(t, w.appTx(t, w.tenantB, stmt), "foreign key")
		})
	}

	// Rows of the platform default in the projects of their own tenant: the
	// schema does not tie a row to the project of its fleet; only Go checks do.
	accepted := map[string]func(ctx context.Context, tx pgx.Tx) error{
		"row of a2 with the fleet of a1": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status) VALUES ($1, $2, $3, 'plugin:example', 'pending')`, w.tenantA, w.a2, fleetA1Default)
			return err
		},
		"move a2 connection with no row to project a1": func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE fleet_connections SET project_id = $1 WHERE id = $2`, w.a1, connA2.ID)
			return err
		},
	}
	for name, stmt := range accepted {
		t.Run("schema accepts: "+name, func(t *testing.T) {
			assert.NoError(t, w.appTx(t, w.tenantA, stmt))
		})
	}
}
