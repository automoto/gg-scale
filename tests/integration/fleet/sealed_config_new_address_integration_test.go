//go:build integration

package fleet_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
)

// sealedConfigMarker is the value of a sealed fleet config key. The example
// plugin writes only the keys and whether a value is still sealed, never a
// value, and the tests check that the marker is not in its call log.
const sealedConfigMarker = "cfg-SEALMARKER-5a1e"

// exampleStart is a start line of the call log of the example plugin.
type exampleStart struct {
	ConnectionID int64    `json:"connection_id"`
	ConfigKeys   []string `json:"config_keys"`
	ConfigSealed bool     `json:"config_sealed"`
}

// sealedWorld is the admin world with a fleet store that seals the config
// values of a plugin fleet under the data key.
type sealedWorld struct {
	adminWorld
	fleets *fleet.PostgresFleetStore
	mgr    *fleet.Manager
}

func startSealedWorld(t *testing.T) sealedWorld {
	t.Helper()
	w := startAdminWorld(t, 5)
	fleets := fleet.NewPostgresFleetStore(w.app, testDataCipher(t))
	fleets.Grants = w.authz
	return sealedWorld{adminWorld: w, fleets: fleets, mgr: fleet.NewManager(w.store, fleets, nil, w.opts)}
}

// sealedFleet creates a fleet on connID with one sealed config value.
func (w sealedWorld) sealedFleet(t *testing.T, connID int64) *fleet.Fleet {
	t.Helper()
	f, err := w.fleets.CreateFleet(context.Background(), w.tenantA, fleet.FleetCreate{
		ProjectID: w.a1, Name: "sealed", Backend: "plugin:example",
		Config: map[string]string{"region_secret": sealedConfigMarker}, ConnectionID: &connID,
	}, w.actor)
	require.NoError(t, err)
	return f
}

func (w sealedWorld) start(t *testing.T, fleetID int64) error {
	t.Helper()
	_, err := w.mgr.Allocate(db.WithTenant(context.Background(), w.tenantA), fleet.AllocationRequest{
		TenantID: w.tenantA, ProjectID: w.a1, FleetID: fleetID, Region: "local", Capacity: 1,
	})
	return err
}

// starts returns the start lines of the call log.
func (w sealedWorld) starts(t *testing.T) []exampleStart {
	t.Helper()
	raw, err := os.ReadFile(w.callLog) // #nosec G304 -- test temp file
	require.NoError(t, err)
	require.NotContains(t, string(raw), sealedConfigMarker)
	var out []exampleStart
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		var line struct {
			Call string `json:"call"`
			exampleStart
		}
		require.NoError(t, json.Unmarshal(sc.Bytes(), &line))
		if line.Call == "allocate" {
			out = append(out, line.exampleStart)
		}
	}
	return out
}

func (w sealedWorld) storedConfigIsSealed(t *testing.T, fleetID int64) bool {
	t.Helper()
	var sealed bool
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT config->>'region_secret' LIKE 'ggseal2:%' FROM fleets WHERE id = $1`, fleetID).Scan(&sealed))
	return sealed
}

// A fleet with a sealed config value moves to a second connection of the
// same plugin at another address. Today the host opens the value and the
// plugin at the new address gets it with no new check: the move does not ask
// for the value again.
func TestSealedConfig_today_a_fleet_moved_to_another_address_gives_the_opened_value_to_the_new_address(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	first := w.create(t, "first")
	in := exampleCreate(w.a1, "second")
	in.Settings = map[string]string{"api_url": "https://203.0.113.20"}
	second, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)
	require.NoError(t, err)
	f := w.sealedFleet(t, first.ID)
	_, err = w.fleets.UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, nil, &second.ID, w.actor)
	require.NoError(t, err)

	// Act
	err = w.start(t, f.ID)

	// Assert
	require.NoError(t, err)
	assert.Equal(t,
		[]any{true, []exampleStart{{ConnectionID: second.ID, ConfigKeys: []string{"region_secret"}}}},
		[]any{w.storedConfigIsSealed(t, f.ID), w.starts(t)})
}

// The address of the connection of a fleet with a sealed config value
// changes, with the secrets of the connection typed again. Today the plugin
// at the new address gets the opened value: the new rule asks for the
// secrets of the connection, not for the sealed values of its fleets.
func TestSealedConfig_today_a_new_address_of_the_connection_gives_the_opened_value_to_the_new_address(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "moved")
	f := w.sealedFleet(t, c.ID)
	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, fleet.ConnectionChange{
		Settings: map[string]string{"api_url": "https://203.0.113.20"},
		Secrets:  fleet.Secrets{"token": replacedToken},
	}, w.actor)
	require.NoError(t, err)

	// Act
	err = w.start(t, f.ID)

	// Assert
	require.NoError(t, err)
	assert.Equal(t,
		[]any{true, []exampleStart{{ConnectionID: c.ID, ConfigKeys: []string{"region_secret"}}}},
		[]any{w.storedConfigIsSealed(t, f.ID), w.starts(t)})
}
