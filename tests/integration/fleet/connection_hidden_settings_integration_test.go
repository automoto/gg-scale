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

// fieldsDown is the example plugin while its field list cannot be read, as
// during a restart.
type fieldsDown struct{ fleet.Backend }

func (fieldsDown) ConnectionFields() ([]fleet.ConnectionField, error) {
	return nil, errors.New("the plugin restarts")
}

// nowSecretSetting stores a connection with a value in the settings that the
// plugin now declares secret, as after a plugin update.
func nowSecretSetting(t *testing.T, w adminWorld) *fleet.Connection {
	t.Helper()
	c := w.create(t, "own")
	w.asOwner(t, `UPDATE fleet_connections SET settings = settings || '{"token": "tok-MOVEDMARKER-31c2"}' WHERE id = $1`, c.ID)
	return c
}

// With no field list the host cannot tell which settings are secret now, so
// Get and List show no setting value, and the list still has the row.
func TestConnectionAdmin_should_show_no_setting_while_the_field_list_is_down(t *testing.T) {
	cases := map[string]func(w adminWorld) map[string]fleet.Backend{
		"plugin not loaded": func(adminWorld) map[string]fleet.Backend { return map[string]fleet.Backend{} },
		"field list fails": func(w adminWorld) map[string]fleet.Backend {
			return map[string]fleet.Backend{"plugin:example": fieldsDown{w.opts.ProjectBackends["plugin:example"]}}
		},
	}
	for name, plugins := range cases {
		t.Run(name+": get", func(t *testing.T) {
			w := startAdminWorld(t, 5)
			c := nowSecretSetting(t, w)
			admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{Plugins: plugins(w), Grants: w.authz})

			got, err := admin.Get(context.Background(), w.tenantA, w.a1, c.ID)

			require.NoError(t, err)
			assert.Empty(t, got.Settings)
		})
		t.Run(name+": list", func(t *testing.T) {
			w := startAdminWorld(t, 5)
			c := nowSecretSetting(t, w)
			admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{Plugins: plugins(w), Grants: w.authz})

			list, err := admin.List(context.Background(), w.tenantA, w.a1)

			require.NoError(t, err)
			require.Len(t, list, 1)
			assert.Equal(t, []any{c.ID, map[string]string{}}, []any{list[0].ID, list[0].Settings})
		})
	}
}

// List leaves out a now secret setting with the field list up, as Get does.
func TestConnectionAdmin_List_should_leave_out_a_setting_whose_field_is_now_secret(t *testing.T) {
	w := startAdminWorld(t, 5)
	nowSecretSetting(t, w)

	list, err := w.admin.List(context.Background(), w.tenantA, w.a1)

	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.NotContains(t, list[0].Settings, "token")
}
