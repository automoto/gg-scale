//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

func errorIsNameTaken(err error) bool {
	return errors.Is(err, fleet.ErrConnectionNameTaken)
}

// Two writes at once pass the first check; the unique index refuses the
// second insert, and the store gives the same fixed error, not the raw
// database error.
func TestConnectionStore_Create_should_give_the_fixed_error_for_a_taken_name(t *testing.T) {
	w := startAdminWorld(t, 5)
	w.create(t, "taken")

	_, err := w.conns.Create(context.Background(), w.tenantA, exampleCreate(w.a1, "taken"))

	require.Error(t, err)
	assert.True(t, errorIsNameTaken(err), "%v", err)
}

// A rename whose name another write takes after the check is refused by the
// unique index, and the update gives the same fixed error.
func TestUpdateConnection_should_give_the_fixed_error_when_the_name_is_taken_after_the_check(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	other := w.create(t, "other")
	lock := w.holdLock(t)
	errs := make(chan error, 1)
	go func() {
		name := "taken"
		_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, fleet.ConnectionChange{Name: &name}, w.actor)
		errs <- err
	}()
	w.waitForLockWaits(t, 1)
	_, err := lock.Exec(context.Background(), `UPDATE fleet_connections SET name = 'taken' WHERE id = $1`, other.ID)
	require.NoError(t, err)

	require.NoError(t, lock.Commit(context.Background()))

	err = <-errs
	assert.True(t, errorIsNameTaken(err), "%v", err)
}
