package fleet_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// The address settings of connection 7 in these tests, and a change of them.
var (
	addressA = map[string]string{"api_url": "https://k8s-7.example.com"}
	addressB = map[string]string{"api_url": "https://203.0.113.20"}
)

func targetRow(raw []byte, connID *int64) sqlcgen.Fleet {
	return sqlcgen.Fleet{ID: ownFleet, ProjectID: ownProject, Backend: "plugin:x", Config: raw, ConnectionID: connID}
}

func TestFleetRowToModel_should_open_a_value_sealed_for_its_connection_and_address(t *testing.T) {
	// Arrange
	c := testDataCipher(t)
	target := fleet.ConnectionSealTargetForTest(7, addressA)
	raw, err := fleet.EncodeFleetConfigForTargetForTest(c, ownProject, ownFleet, target, "plugin:x", map[string]string{"api_token": sealMarker})
	require.NoError(t, err)

	// Act
	f, err := fleet.FleetRowToModelForTargetForTest(c, targetRow(raw, ptr(int64(7))), target)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, sealMarker, f.Config["api_token"])
}

func TestFleetRowToModel_should_not_open_a_value_for_another_target(t *testing.T) {
	sealedFor := fleet.ConnectionSealTargetForTest(7, addressA)
	tests := []struct {
		name      string
		sealedFor string
		openedOn  string
		connID    *int64
	}{
		{"another connection", sealedFor, fleet.ConnectionSealTargetForTest(8, addressA), ptr(int64(8))},
		{"another address of the connection", sealedFor, fleet.ConnectionSealTargetForTest(7, addressB), ptr(int64(7))},
		{"the platform default", sealedFor, "", nil},
		{"a connection, for a platform default value", "", sealedFor, ptr(int64(7))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			c := testDataCipher(t)
			raw, err := fleet.EncodeFleetConfigForTargetForTest(c, ownProject, ownFleet, tt.sealedFor, "plugin:x", map[string]string{"api_token": sealMarker})
			require.NoError(t, err)

			// Act
			f, err := fleet.FleetRowToModelForTargetForTest(c, targetRow(raw, tt.connID), tt.openedOn)

			// Assert
			require.NoError(t, err)
			_, openErr := f.OpenedConfig(t.Context())
			assert.Equal(t, []any{"", true, true}, []any{f.Config["api_token"], openErr != nil, f.NeedsConfigEntry()})
		})
	}
}

func TestFleetRowToModel_should_refuse_a_connection_fleet_with_the_error_of_another_target(t *testing.T) {
	// Arrange
	c := testDataCipher(t)
	raw, err := fleet.EncodeFleetConfigForTargetForTest(c, ownProject, ownFleet, fleet.ConnectionSealTargetForTest(7, addressA), "plugin:x", map[string]string{"api_token": sealMarker})
	require.NoError(t, err)
	f, err := fleet.FleetRowToModelForTargetForTest(c, targetRow(raw, ptr(int64(7))), fleet.ConnectionSealTargetForTest(7, addressB))
	require.NoError(t, err)

	// Act
	_, err = f.OpenedConfig(t.Context())

	// Assert
	assert.ErrorIs(t, err, fleet.ErrConfigForOtherTarget)
}

// The conversion does not list a fleet on a connection, so a value with no
// data prefix can stay there. The read never takes it as plain text.
func TestFleetRowToModel_should_refuse_a_plain_value_of_a_connection_fleet(t *testing.T) {
	// Arrange
	c := testDataCipher(t)
	f, err := fleet.FleetRowToModelForTargetForTest(c, targetRow([]byte(`{"api_token":"plain-token"}`), ptr(int64(7))), fleet.ConnectionSealTargetForTest(7, addressA))
	require.NoError(t, err)

	// Act
	cfg, err := f.OpenedConfig(t.Context())

	// Assert
	assert.Equal(t, []any{true, map[string]string(nil)}, []any{errors.Is(err, fleet.ErrConfigForOtherTarget), cfg})
}

// A platform default value that the release before this one sealed: the row
// data is the project, the fleet and the key, with nothing more.
func TestFleetRowToModel_should_open_a_platform_default_value_of_the_previous_release(t *testing.T) {
	// Arrange
	c := testDataCipher(t)
	frame, err := c.SealRow([]byte(sealMarker), secretseal.RowAD("fleets.config", "5", "9", "api_token"))
	require.NoError(t, err)
	raw := configJSON(t, "api_token", "ggseal2:"+base64.StdEncoding.EncodeToString(frame))

	// Act
	f, err := fleet.FleetRowToModelForTest(c, ownRow(raw))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, sealMarker, f.Config["api_token"])
}

func TestConnectionSealTarget_should_differ_for_settings_that_join_to_the_same_text(t *testing.T) {
	// Act
	first := fleet.ConnectionSealTargetForTest(7, map[string]string{"a": "bc"})
	second := fleet.ConnectionSealTargetForTest(7, map[string]string{"ab": "c"})

	// Assert
	assert.NotEqual(t, first, second)
}

func TestConnectionSealTarget_should_hold_no_setting_value(t *testing.T) {
	// Act
	target := fleet.ConnectionSealTargetForTest(7, addressA)

	// Assert
	assert.False(t, strings.Contains(target, "k8s-7"))
}

func TestRetypeSealedError_should_name_the_keys_and_no_value(t *testing.T) {
	// Act
	err := fleet.RetypeSealedError([]string{"region_key", "api_token"})

	// Assert
	assert.Equal(t, "The fleet moves to another backend target, so its secret config values must be entered again. Enter a new value for each of these keys, or remove the key: api_token, region_key.", err.Error())
}

// sealedConnFleetID is a fleet of plugin example on connection 7 whose value
// is sealed for the address that connection 7 has first.
const sealedConnFleetID = 4

// newSealedConnWorld is connWorld with connection 7 of plugin example and
// fleet 4 on it, read through the real row decode.
func newSealedConnWorld(t *testing.T) *connWorld {
	t.Helper()
	w := newConnWorld()
	w.conns.update(7, func(c *fleet.Connection) { c.Plugin, c.Settings = "example", addressA })
	w.opts.ProjectBackends = map[string]fleet.Backend{"plugin:example": w.backend}
	c := testDataCipher(t)
	target := fleet.ConnectionSealTargetForTest(7, addressA)
	raw, err := fleet.EncodeFleetConfigForTargetForTest(c, 2, sealedConnFleetID, target, "plugin:example", map[string]string{"api_token": sealMarker})
	require.NoError(t, err)
	row := sqlcgen.Fleet{ID: sealedConnFleetID, TenantID: 1, ProjectID: 2, Name: "sealed", Backend: "plugin:example", Config: raw, ConnectionID: ptr(int64(7))}
	f, err := fleet.FleetRowToModelForTargetForTest(c, row, target)
	require.NoError(t, err)
	w.fleets.byID[sealedConnFleetID] = f
	return w
}

func TestAllocate_should_send_a_value_sealed_for_the_address_of_the_connection(t *testing.T) {
	// Arrange
	w := newSealedConnWorld(t)

	// Act
	_, err := w.manager().Allocate(t.Context(), connReq(sealedConnFleetID))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []string{"allocate"}, w.backend.callNames())
}

func TestAllocate_should_refuse_a_value_sealed_for_another_address_of_the_connection(t *testing.T) {
	// Arrange
	w := newSealedConnWorld(t)
	w.conns.update(7, func(c *fleet.Connection) { c.Settings = addressB })

	// Act
	_, err := w.manager().Allocate(t.Context(), connReq(sealedConnFleetID))

	// Assert
	assert.Equal(t, []any{true, []string(nil)}, []any{errors.Is(err, fleet.ErrConfigForOtherTarget), w.backend.callNames()})
}

// The address changes after the read of the fleet and the first read of the
// connection: the insert reads the new address, and the start stops there.
func TestAllocate_should_refuse_when_the_second_read_of_the_connection_has_another_address(t *testing.T) {
	// Arrange
	w := newSealedConnWorld(t)
	recheck := w.store.recheck
	w.store.recheck = func(ref fleet.ConnectionRef) (*fleet.Connection, error) {
		c, err := recheck(ref)
		if c != nil {
			c.Settings = addressB
		}
		return c, err
	}

	// Act
	_, err := w.manager().Allocate(t.Context(), connReq(sealedConnFleetID))

	// Assert
	assert.Equal(t, []any{true, []string(nil), 0}, []any{errors.Is(err, fleet.ErrConfigForOtherTarget), w.backend.callNames(), len(w.store.allocations)})
}

// A server that started on the platform default, whose start answer was
// lost, is stopped by its label after its fleet moved to a connection. A
// sealed config is now for the connection, so the label search on the
// platform default gets no config. A plain config goes as before.
func TestManagerDeallocate_should_not_send_the_config_of_a_fleet_that_moved_to_a_connection(t *testing.T) {
	cases := []struct {
		name    string
		backend string
		config  map[string]string
		want    map[string]string
	}{
		{"should_send_no_sealed_config", "plugin:x", map[string]string{"api_token": sealMarker}, nil},
		{"should_send_the_plain_config", fleet.AgonesBackend, map[string]string{"fleet_name": "gs"}, map[string]string{"fleet_name": "gs"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			c := testDataCipher(t)
			target := fleet.ConnectionSealTargetForTest(7, addressA)
			raw, err := fleet.EncodeFleetConfigForTargetForTest(c, 2, 1, target, tc.backend, tc.config)
			require.NoError(t, err)
			row := sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: tc.backend, Config: raw, ConnectionID: ptr(int64(7))}
			store := newFakeStore()
			backend := &configCleaner{fakeBackend: &fakeBackend{name: tc.backend}}
			mgr := fleet.NewManager(store, targetFleetStore{rowFleetStore: rowFleetStore{cipher: c, row: row}, target: target}, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})
			req := sampleReq()
			req.Labels = map[string]string{"ggscale.dev/resolution-id": "mm_moved"}
			id, _, err := store.InsertPending(t.Context(), req, backend.name, nil)
			require.NoError(t, err)
			store.allocations[id].RequestedAt = staleStart

			// Act
			err = mgr.Deallocate(t.Context(), id)

			// Assert
			assert.Equal(t, []any{nil, fleet.StatusShutdown, []map[string]string{tc.want}},
				[]any{err, store.allocations[id].Status, backend.configs})
		})
	}
}

// configCleaner records the config of each cleanup call.
type configCleaner struct {
	*fakeBackend
	configs []map[string]string
}

func (b *configCleaner) CleanupResolution(_ context.Context, _ *fleet.Connection, _ int64, _ string, config map[string]string) error {
	b.configs = append(b.configs, config)
	return nil
}

// targetFleetStore serves one row opened for target.
type targetFleetStore struct {
	rowFleetStore
	target string
}

func (s targetFleetStore) GetByID(context.Context, int64) (*fleet.Fleet, error) {
	return fleet.FleetRowToModelForTargetForTest(s.cipher, s.row, s.target)
}
