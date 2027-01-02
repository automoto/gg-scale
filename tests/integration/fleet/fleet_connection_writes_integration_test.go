//go:build integration

package fleet_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

func (w adminWorld) fleets() *fleet.PostgresFleetStore {
	s := fleet.NewPostgresFleetStore(w.app, nil)
	s.Grants = w.authz
	return s
}

func (w adminWorld) createFleetOn(t *testing.T, connID *int64, cfg map[string]string) (*fleet.Fleet, error) {
	t.Helper()
	return w.fleets().CreateFleet(context.Background(), w.tenantA, fleet.FleetCreate{
		ProjectID: w.a1, Name: "f-" + time.Now().Format("150405.000000000"), Backend: "plugin:example", Config: cfg, ConnectionID: connID,
	}, w.actor)
}

func TestCreateFleet_should_store_the_connection_of_the_project(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	f, err := w.createFleetOn(t, &c.ID, nil)

	require.NoError(t, err)
	assert.Equal(t, &c.ID, f.ConnectionID)
}

func TestCreateFleet_should_refuse_a_bad_connection(t *testing.T) {
	cases := map[string]struct {
		change func(w adminWorld, c *fleet.Connection) (cfg map[string]string, backend string)
		want   error
	}{
		"of another project": {change: func(w adminWorld, c *fleet.Connection) (map[string]string, string) {
			w.asOwner(t, `UPDATE fleet_connections SET project_id = $1 WHERE id = $2`, w.a2, c.ID)
			return nil, "plugin:example"
		}, want: fleet.ErrConnectionGone},
		"deleted": {change: func(w adminWorld, c *fleet.Connection) (map[string]string, string) {
			w.asOwner(t, `UPDATE fleet_connections SET deleted_at = now() WHERE id = $1`, c.ID)
			return nil, "plugin:example"
		}, want: fleet.ErrConnectionGone},
		"of another plugin": {change: func(adminWorld, *fleet.Connection) (map[string]string, string) {
			return nil, "plugin:other"
		}, want: fleet.ErrFleetBackendMismatch},
		"with the namespace key": {change: func(adminWorld, *fleet.Connection) (map[string]string, string) {
			return map[string]string{"namespace": "other"}, "plugin:example"
		}, want: fleet.ErrServerSetKeyOnConnection},
		"with a ggscale selector key": {change: func(adminWorld, *fleet.Connection) (map[string]string, string) {
			return map[string]string{"selector.ggscale.dev/project": "9"}, "plugin:example"
		}, want: fleet.ErrServerSetKeyOnConnection},
		"without the grant": {change: func(w adminWorld, _ *fleet.Connection) (map[string]string, string) {
			w.asOwner(t, `UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'fleet_connections'`, w.tenantA)
			return nil, "plugin:example"
		}, want: fleet.ErrFeatureRevoked},
	}
	w := startAdminWorld(t, 20)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w.asOwner(t, `UPDATE feature_grants SET enabled = true WHERE tenant_id = $1 AND feature = 'fleet_connections'`, w.tenantA)
			c := w.create(t, "c-"+time.Now().Format("150405.000000000"))
			cfg, backend := tc.change(w, c)

			_, err := w.fleets().CreateFleet(context.Background(), w.tenantA, fleet.FleetCreate{
				ProjectID: w.a1, Name: "f-" + time.Now().Format("150405.000000000"), Backend: backend, Config: cfg, ConnectionID: &c.ID,
			}, w.actor)

			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestUpdateFleetWithConnection_should_move_a_fleet_to_a_connection_and_back(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, nil, nil)
	require.NoError(t, err)

	moved, err := w.fleets().UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, nil, &c.ID, w.actor)
	require.NoError(t, err)
	back, err := w.fleets().UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, nil, nil, w.actor)
	require.NoError(t, err)

	assert.Equal(t, []any{&c.ID, (*int64)(nil)}, []any{moved.ConnectionID, back.ConnectionID})
}

// A delete that holds the connection row commits while the move waits for
// it: the move reads the row again and refuses.
func TestUpdateFleetWithConnection_should_not_move_to_a_connection_deleted_at_the_same_time(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, nil, nil)
	require.NoError(t, err)
	ctx := context.Background()
	del, err := w.owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = del.Rollback(ctx) })
	_, err = del.Exec(ctx, `UPDATE fleet_connections SET deleted_at = now(), credentials = '{}' WHERE id = $1`, c.ID)
	require.NoError(t, err)
	errs := make(chan error, 1)
	go func() {
		_, err := w.fleets().UpdateFleetWithConnection(ctx, w.tenantA, w.a1, f.ID, nil, nil, &c.ID, w.actor)
		errs <- err
	}()
	require.Eventually(t, func() bool {
		var n int
		err := w.owner.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND state = 'active'`).Scan(&n)
		return err == nil && n == 1
	}, 20*time.Second, 10*time.Millisecond, "the move did not wait for the delete")

	require.NoError(t, del.Commit(ctx))

	assert.ErrorIs(t, <-errs, fleet.ErrConnectionGone)
}

func TestUpdateFleetWithConnection_should_refuse_a_fleet_with_the_namespace_key(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, nil, map[string]string{"namespace": "other"})
	require.NoError(t, err)

	// The move carries the config: a move with no config keeps saved secret
	// values, which is refused before this check.
	_, err = w.fleets().UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, map[string]string{"namespace": "other"}, &c.ID, w.actor)

	assert.ErrorIs(t, err, fleet.ErrServerSetKeyOnConnection)
}

func TestUpdateFleet_on_a_connection_should_refuse_the_namespace_key(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, &c.ID, nil)
	require.NoError(t, err)

	_, err = w.fleets().UpdateFleet(context.Background(), w.tenantA, w.a1, f.ID, nil, map[string]string{"namespace": "other"}, w.actor)

	assert.ErrorIs(t, err, fleet.ErrServerSetKeyOnConnection)
}

func TestRestoreFleet_should_refuse_when_the_connection_is_deleted(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, &c.ID, nil)
	require.NoError(t, err)
	require.NoError(t, w.fleets().DeleteFleet(context.Background(), w.tenantA, w.a1, f.ID, w.actor))
	require.NoError(t, w.admin.DeleteConnection(context.Background(), w.tenantA, w.a1, c.ID, w.actor))

	_, err = w.fleets().RestoreFleet(context.Background(), w.tenantA, w.a1, f.ID, w.actor)

	assert.ErrorIs(t, err, fleet.ErrConnectionGone)
}
