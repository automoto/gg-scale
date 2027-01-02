//go:build integration

package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// A change of a locked field while a server runs is refused before any call:
// see TestConnectionAdmin_should_refuse_before_any_call.

// A change that keeps the locked fields is still tested while a server runs.
func TestTestChangeValues_should_test_a_change_of_a_free_field_while_a_server_runs(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.insertRow(t, c.ID, "ready", false)

	_, err := w.admin.TestChangeValues(context.Background(), w.tenantA, w.a1, c.ID,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": replacedToken}})

	assert.NoError(t, err)
}
