//go:build integration

package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
)

// An optional secret that the owner clears is gone from the stored
// connection, the save passes its test with the plugin, and a server starts
// and stops on the connection after it.
func TestUpdateConnection_should_clear_an_optional_secret(t *testing.T) {
	w := startAdminWorld(t, 5, "GGSCALE_EXAMPLE_OPTIONAL_FIELD=1")
	in := exampleCreate(w.a1, "own")
	in.Secrets["region_key"] = "region-OPTMARKER-5e1a"
	c, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)
	require.NoError(t, err)
	f, err := w.createFleetOn(t, &c.ID, nil)
	require.NoError(t, err)

	updated, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{ClearSecrets: []string{"region_key"}}, w.actor)
	require.NoError(t, err)
	alloc, startErr := w.allocate(t, w.tenantA, w.a1, f.ID)
	require.NoError(t, startErr)

	assert.Equal(t, []any{[]string{"region_key", "token"}, []string{"token"}, nil},
		[]any{c.SecretKeys, updated.SecretKeys, w.mgr.Deallocate(db.WithTenant(context.Background(), w.tenantA), alloc.ID)})
}
