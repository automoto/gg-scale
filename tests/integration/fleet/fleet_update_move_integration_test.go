//go:build integration

package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
)

func TestUpdateFleetWithConnection_should_change_the_name_and_the_connection(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, nil, nil)
	require.NoError(t, err)
	name := "renamed"

	got, err := w.fleets().UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, &name, nil, &c.ID, w.actor)

	require.NoError(t, err)
	assert.Equal(t, []any{"renamed", &c.ID}, []any{got.Name, got.ConnectionID})
}

// A refused move leaves the name and the config as they were: the change and
// the move are one transaction.
func TestUpdateFleetWithConnection_should_change_nothing_when_the_move_is_refused(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, nil, map[string]string{"fleet_name": "before"})
	require.NoError(t, err)
	name := "renamed"

	_, err = w.fleets().UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, &name,
		map[string]string{"namespace": "other"}, &c.ID, w.actor)

	ctx := db.WithTenant(context.Background(), w.tenantA)
	after, getErr := w.fleets().GetByID(ctx, f.ID)
	require.NoError(t, getErr)
	cfg, cfgErr := after.OpenedConfig(ctx)
	require.NoError(t, cfgErr)
	assert.Equal(t, []any{true, f.Name, map[string]string{"fleet_name": "before"}, (*int64)(nil)},
		[]any{err != nil, after.Name, cfg, after.ConnectionID})
}

// The checks see the state after the change: a config without the namespace
// key can move to a connection in the same call that removes the key.
func TestUpdateFleetWithConnection_should_check_the_new_config_for_the_move(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	f, err := w.createFleetOn(t, nil, map[string]string{"namespace": "other"})
	require.NoError(t, err)

	got, err := w.fleets().UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, map[string]string{}, &c.ID, w.actor)

	require.NoError(t, err)
	assert.Equal(t, &c.ID, got.ConnectionID)
}

// A move while a server of the fleet runs is allowed: the server stays on
// the connection of its row, and its stop uses that connection.
func TestUpdateFleetWithConnection_should_move_a_fleet_with_a_running_server(t *testing.T) {
	w := startAdminWorld(t, 5)
	c1, c2 := w.create(t, "first"), w.create(t, "second")
	f, err := w.createFleetOn(t, &c1.ID, nil)
	require.NoError(t, err)
	alloc, err := w.allocate(t, w.tenantA, w.a1, f.ID)
	require.NoError(t, err)

	_, moveErr := w.fleets().UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, nil, &c2.ID, w.actor)

	stopErr := w.mgr.Deallocate(db.WithTenant(context.Background(), w.tenantA), alloc.ID)

	var stopConn int64
	for _, call := range w.calls(t) {
		if call.Call == "deallocate" {
			stopConn = call.ConnectionID
		}
	}
	assert.Equal(t, []any{nil, &c1.ID, nil, c1.ID}, []any{moveErr, w.rowConnection(t, alloc.ID), stopErr, stopConn})
}
