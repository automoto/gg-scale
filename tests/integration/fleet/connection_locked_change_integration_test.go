//go:build integration

package fleet_test

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/netguard"
)

// A change of a field that is locked while a server runs is refused before
// the address lookup, the test limit and the plugin call, in the save and in
// the test of the change: the plugin never gets the new address.
func TestConnectionAdmin_should_refuse_a_locked_change_before_any_call_while_a_server_runs(t *testing.T) {
	change := fleet.ConnectionChange{
		Settings: map[string]string{"api_url": "https://backend.example.net"}, Secrets: fleet.Secrets{"token": replacedToken},
	}
	calls := map[string]func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error{
		"update": func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
			_, _, err := admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, change, w.actor)
			return err
		},
		"test of change values": func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
			_, err := admin.TestChangeValues(context.Background(), w.tenantA, w.a1, c.ID, change)
			return err
		},
	}
	for name, run := range calls {
		t.Run(name, func(t *testing.T) {
			// Arrange
			w := startAdminWorld(t, 5)
			c := w.create(t, "own")
			w.insertRow(t, c.ID, "ready", false)
			lookups := &atomic.Int32{}
			admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{
				Plugins: w.opts.ProjectBackends, Grants: w.authz, MaxPerProject: 5, TestTimeout: 10 * time.Second,
				TestsPerMinute: 1, Resolver: countingResolver{n: lookups},
				Policy: netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
			})
			callsBefore := len(w.calls(t))

			// Act
			err := run(w, admin, c)

			// Assert
			_, budgetErr := admin.TestSavedConnection(context.Background(), w.tenantA, w.a1, c.ID)
			assert.Equal(t, []any{true, int32(0), callsBefore + 1, nil},
				[]any{assert.ErrorIs(t, err, fleet.ErrConnectionInUse), lookups.Load(), len(w.calls(t)), budgetErr})
		})
	}
}

// A change that keeps the locked fields is still tested while a server runs.
func TestTestChangeValues_should_test_a_change_of_a_free_field_while_a_server_runs(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.insertRow(t, c.ID, "ready", false)

	_, err := w.admin.TestChangeValues(context.Background(), w.tenantA, w.a1, c.ID,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": replacedToken}})

	assert.NoError(t, err)
}
