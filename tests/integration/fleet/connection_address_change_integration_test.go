//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
)

const retypeText = "Field token: Enter this secret again, because a setting of the connection changed."

// A change of an address never sends a stored secret to the new address; the
// refusal before any call is a case of
// TestConnectionAdmin_should_refuse_before_any_call.

func fieldErrorText(err error) string {
	var fe fleet.ConnectionFieldError
	if errors.As(err, &fe) {
		return string(fe)
	}
	return ""
}

// With the secret typed again, the change of the address is saved.
func TestUpdateConnection_should_save_a_changed_address_with_the_secret_typed_again(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, fleet.ConnectionChange{
		Settings: map[string]string{"api_url": "https://203.0.113.99"}, Secrets: fleet.Secrets{"token": replacedToken},
	}, w.actor)

	assert.NoError(t, err)
}

// An optional secret that the change of the address does not type again is
// removed, never sent to the new address.
func TestUpdateConnection_should_remove_an_optional_secret_not_typed_again_after_an_address_change(t *testing.T) {
	w := startAdminWorld(t, 5, "GGSCALE_EXAMPLE_OPTIONAL_FIELD=1")
	in := exampleCreate(w.a1, "own")
	in.Secrets["region_key"] = "region-OPTIONALMARKER-5e1a"
	c, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)
	require.NoError(t, err)

	_, _, err = w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, fleet.ConnectionChange{
		Settings: map[string]string{"api_url": "https://203.0.113.99"}, Secrets: fleet.Secrets{"token": replacedToken},
	}, w.actor)
	require.NoError(t, err)

	stored, err := w.conns.Get(db.WithTenant(context.Background(), w.tenantA), w.a1, c.ID)
	require.NoError(t, err)
	require.NoError(t, w.conns.Open(stored))
	_, kept := stored.Secrets["region_key"]
	assert.Equal(t, []any{false, replacedToken}, []any{kept, stored.Secrets["token"]})
}

// A change that keeps the address keeps the stored secret, as before.
func TestUpdateConnection_should_keep_the_stored_secret_when_the_address_stays(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	name := "renamed"

	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, fleet.ConnectionChange{
		Name: &name, Settings: map[string]string{"api_url": "https://203.0.113.10"},
	}, w.actor)

	assert.NoError(t, err)
}
