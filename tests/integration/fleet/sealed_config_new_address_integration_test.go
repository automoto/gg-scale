//go:build integration

package fleet_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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

// second creates a second connection of the same plugin at another address.
func (w sealedWorld) second(t *testing.T) *fleet.Connection {
	t.Helper()
	in := exampleCreate(w.a1, "second")
	in.Settings = map[string]string{"api_url": "https://203.0.113.20"}
	c, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)
	require.NoError(t, err)
	return c
}

// connectionOf returns the connection that the stored fleet row points to.
func (w sealedWorld) connectionOf(t *testing.T, fleetID int64) *int64 {
	t.Helper()
	var id *int64
	require.NoError(t, w.owner.QueryRow(context.Background(), `SELECT connection_id FROM fleets WHERE id = $1`, fleetID).Scan(&id))
	return id
}

func (w sealedWorld) changeAddress(t *testing.T, c *fleet.Connection) {
	t.Helper()
	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, fleet.ConnectionChange{
		Settings: map[string]string{"api_url": "https://203.0.113.20"},
		Secrets:  fleet.Secrets{"token": replacedToken},
	}, w.actor)
	require.NoError(t, err)
}

// A move to a second connection at another address that keeps the sealed
// value is refused: the value was entered for the first target. The error
// names the key and the fleet stays where it was.
func TestSealedConfig_should_refuse_a_move_to_another_address_that_keeps_the_sealed_value(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	first := w.create(t, "first")
	second := w.second(t)
	f := w.sealedFleet(t, first.ID)

	// Act
	_, err := w.fleets.UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, nil, &second.ID, w.actor)

	// Assert
	var invalid fleet.InvalidError
	assert.Equal(t,
		[]any{true, true, &first.ID},
		[]any{errors.As(err, &invalid), strings.Contains(invalid.Error(), ": region_secret."), w.connectionOf(t, f.ID)})
}

func TestSealedConfig_should_refuse_a_move_to_the_platform_default_that_keeps_the_sealed_value(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "first")
	f := w.sealedFleet(t, c.ID)

	// Act
	_, err := w.fleets.UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, nil, nil, w.actor)

	// Assert
	var invalid fleet.InvalidError
	assert.Equal(t, []any{true, &c.ID}, []any{errors.As(err, &invalid), w.connectionOf(t, f.ID)})
}

func TestSealedConfig_should_refuse_a_move_from_the_platform_default_that_keeps_the_sealed_value(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "first")
	f, err := w.fleets.CreateFleet(context.Background(), w.tenantA, fleet.FleetCreate{
		ProjectID: w.a1, Name: "default", Backend: "plugin:example", Config: map[string]string{"region_secret": sealedConfigMarker},
	}, w.actor)
	require.NoError(t, err)

	// Act
	_, err = w.fleets.UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil, nil, &c.ID, w.actor)

	// Assert
	var invalid fleet.InvalidError
	assert.Equal(t, []any{true, (*int64)(nil)}, []any{errors.As(err, &invalid), w.connectionOf(t, f.ID)})
}

// A move with a newly typed value seals it for the new target, and the
// plugin at the new address gets it.
func TestSealedConfig_should_start_at_the_new_address_with_a_value_typed_for_the_move(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	first := w.create(t, "first")
	second := w.second(t)
	f := w.sealedFleet(t, first.ID)
	_, err := w.fleets.UpdateFleetWithConnection(context.Background(), w.tenantA, w.a1, f.ID, nil,
		map[string]string{"region_secret": "cfg-TYPEDAGAIN-1"}, &second.ID, w.actor)
	require.NoError(t, err)

	// Act
	err = w.start(t, f.ID)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []exampleStart{{ConnectionID: second.ID, ConfigKeys: []string{"region_secret"}}}, w.starts(t))
}

// A move that skips the write check (here by SQL) still sends nothing: the
// value is bound to the first target and does not open on the second.
func TestSealedConfig_should_refuse_the_start_of_a_fleet_moved_without_the_check(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	first := w.create(t, "first")
	second := w.second(t)
	f := w.sealedFleet(t, first.ID)
	w.asOwner(t, `UPDATE fleets SET connection_id = $1 WHERE id = $2`, second.ID, f.ID)

	// Act
	err := w.start(t, f.ID)

	// Assert
	assert.Equal(t, []any{true, []exampleStart(nil)}, []any{errors.Is(err, fleet.ErrConfigForOtherTarget), w.starts(t)})
}

// The address of the connection of a fleet with a sealed config value
// changes, with the secrets of the connection typed again. The sealed value
// was entered for the old address, so the start is refused and the plugin at
// the new address gets nothing.
func TestSealedConfig_should_refuse_the_start_after_a_new_address_of_the_connection(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "moved")
	f := w.sealedFleet(t, c.ID)
	w.changeAddress(t, c)

	// Act
	err := w.start(t, f.ID)

	// Assert
	assert.Equal(t,
		[]any{true, true, []exampleStart(nil)},
		[]any{w.storedConfigIsSealed(t, f.ID), errors.Is(err, fleet.ErrConfigForOtherTarget), w.starts(t)})
}

func TestSealedConfig_should_mark_the_fleet_after_a_new_address_of_the_connection(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "moved")
	f := w.sealedFleet(t, c.ID)
	w.changeAddress(t, c)

	// Act
	got, err := w.fleets.GetByID(db.WithTenant(context.Background(), w.tenantA), f.ID)

	// Assert
	require.NoError(t, err)
	assert.True(t, got.NeedsConfigEntry())
}

func TestSealedConfig_should_mark_a_restored_fleet_after_a_new_address_of_the_connection(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "moved")
	f := w.sealedFleet(t, c.ID)
	require.NoError(t, w.fleets.DeleteFleet(context.Background(), w.tenantA, w.a1, f.ID, w.actor))
	w.changeAddress(t, c)

	// Act
	got, err := w.fleets.RestoreFleet(context.Background(), w.tenantA, w.a1, f.ID, w.actor)

	// Assert
	require.NoError(t, err)
	assert.True(t, got.NeedsConfigEntry())
}

func TestSealedConfig_should_start_at_the_new_address_after_the_value_is_entered_again(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "moved")
	f := w.sealedFleet(t, c.ID)
	w.changeAddress(t, c)
	_, err := w.fleets.UpdateFleet(context.Background(), w.tenantA, w.a1, f.ID, nil, map[string]string{"region_secret": "cfg-TYPEDAGAIN-2"}, w.actor)
	require.NoError(t, err)

	// Act
	err = w.start(t, f.ID)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []exampleStart{{ConnectionID: c.ID, ConfigKeys: []string{"region_secret"}}}, w.starts(t))
}

// A rename that keeps the saved value on the same target still starts.
func TestSealedConfig_should_keep_the_saved_value_on_the_same_target(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "own")
	f := w.sealedFleet(t, c.ID)
	name := "renamed"
	_, err := w.fleets.UpdateFleetKeeping(context.Background(), w.tenantA, w.a1, f.ID, &name,
		map[string]string{"region_secret": ""}, []string{"region_secret"}, w.actor)
	require.NoError(t, err)

	// Act
	err = w.start(t, f.ID)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []exampleStart{{ConnectionID: c.ID, ConfigKeys: []string{"region_secret"}}}, w.starts(t))
}

// A form read before the address changed asks to keep the saved value. The
// store opens it for the target of the write, so the value does not move to
// the new address.
func TestSealedConfig_should_refuse_to_keep_a_saved_value_after_a_new_address(t *testing.T) {
	// Arrange
	w := startSealedWorld(t)
	c := w.create(t, "moved")
	f := w.sealedFleet(t, c.ID)
	w.changeAddress(t, c)

	// Act
	_, err := w.fleets.UpdateFleetKeeping(context.Background(), w.tenantA, w.a1, f.ID, nil,
		map[string]string{"region_secret": ""}, []string{"region_secret"}, w.actor)

	// Assert
	assert.ErrorIs(t, err, fleet.ErrConfigForOtherTarget)
}
