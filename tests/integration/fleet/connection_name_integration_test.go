//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/netguard"
)

// A name that a live connection of the project has is refused before the
// address lookup, the test limit and the plugin test: the new credentials
// never reach the backend.
func TestConnectionAdmin_should_refuse_a_taken_name_before_any_call(t *testing.T) {
	calls := map[string]func(w adminWorld, admin *fleet.ConnectionAdmin, other *fleet.Connection) error{
		"create": func(w adminWorld, admin *fleet.ConnectionAdmin, _ *fleet.Connection) error {
			in := exampleCreate(w.a1, "taken")
			in.Settings["api_url"] = "https://backend.example.net"
			_, _, err := admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)
			return err
		},
		"rename": func(w adminWorld, admin *fleet.ConnectionAdmin, other *fleet.Connection) error {
			name := "taken"
			_, _, err := admin.UpdateConnection(context.Background(), w.tenantA, w.a1, other.ID, other.Version,
				fleet.ConnectionChange{Name: &name, Settings: map[string]string{"api_url": "https://backend.example.net"}}, w.actor)
			return err
		},
	}
	for name, run := range calls {
		t.Run(name, func(t *testing.T) {
			// Arrange
			w := startAdminWorld(t, 5)
			taken := w.create(t, "taken")
			other := w.create(t, "other")
			lookups := &atomic.Int32{}
			admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{
				Plugins: w.opts.ProjectBackends, Grants: w.authz, MaxPerProject: 5, TestTimeout: 10 * time.Second,
				TestsPerMinute: 1, Resolver: countingResolver{n: lookups},
				Policy: netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
			})
			callsBefore := len(w.calls(t))

			// Act
			err := run(w, admin, other)

			// Assert
			_, budgetErr := admin.TestSavedConnection(context.Background(), w.tenantA, w.a1, taken.ID)
			assert.Equal(t, []any{true, int32(0), callsBefore + 1, nil},
				[]any{errorIsNameTaken(err), lookups.Load(), len(w.calls(t)), budgetErr})
		})
	}
}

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
