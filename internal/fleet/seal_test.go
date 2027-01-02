package fleet_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/secretseal"
)

const sealMarker = "tok-SEALMARKER-7f3a"

func testCipher(t *testing.T) *secretseal.Cipher {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	c, err := secretseal.NewCipherKeyring(key)
	require.NoError(t, err)
	return c
}

func TestEncodeFleetConfig_should_not_store_a_plain_plugin_value(t *testing.T) {
	raw, err := fleet.EncodeFleetConfigForTest(testCipher(t), 0, 0, "plugin:x", map[string]string{"api_token": sealMarker})

	require.NoError(t, err)
	assert.NotContains(t, string(raw), sealMarker)
}

func TestEncodeFleetConfig_should_keep_plugin_keys_plain(t *testing.T) {
	raw, err := fleet.EncodeFleetConfigForTest(testCipher(t), 0, 0, "plugin", map[string]string{"api_token": sealMarker})

	require.NoError(t, err)
	assert.Contains(t, string(raw), `"api_token"`)
}

func TestEncodeFleetConfig_should_keep_agones_values_plain(t *testing.T) {
	raw, err := fleet.EncodeFleetConfigForTest(testCipher(t), 0, 0, fleet.AgonesBackend, map[string]string{"fleet_name": sealMarker})

	require.NoError(t, err)
	assert.Contains(t, string(raw), sealMarker)
}

func TestEncodeFleetConfig_should_store_plain_when_no_cipher(t *testing.T) {
	raw, err := fleet.EncodeFleetConfigForTest(nil, 0, 0, "plugin:x", map[string]string{"api_token": sealMarker})

	require.NoError(t, err)
	assert.JSONEq(t, `{"api_token":"`+sealMarker+`"}`, string(raw))
}

// sealedValue returns a value as the store writes it for a plugin config.
func sealedValue(t *testing.T, c *secretseal.Cipher, plain string) string {
	t.Helper()
	raw, err := fleet.EncodeFleetConfigForTest(c, 0, 0, "plugin:x", map[string]string{"v": plain})
	require.NoError(t, err)
	var m map[string]string
	require.NoError(t, json.Unmarshal(raw, &m))
	return m["v"]
}

func configJSON(t *testing.T, key, value string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]string{key: value})
	require.NoError(t, err)
	return b
}

func TestFleetRowToModel_should_read_the_connection_id(t *testing.T) {
	id := int64(12)

	f, err := fleet.FleetRowToModelForTest(nil, sqlcgen.Fleet{Backend: "plugin:x", Config: []byte("{}"), ConnectionID: &id})

	require.NoError(t, err)
	assert.Equal(t, &id, f.ConnectionID)
}

func TestFleetRowToModel_should_read_no_connection_as_the_platform_default(t *testing.T) {
	f, err := fleet.FleetRowToModelForTest(nil, sqlcgen.Fleet{Backend: "plugin:x", Config: []byte("{}")})

	require.NoError(t, err)
	assert.Nil(t, f.ConnectionID)
}

func TestFleetRowToModel_reads_a_plugin_config(t *testing.T) {
	c := testCipher(t)
	tests := []struct {
		name   string
		cipher *secretseal.Cipher
		value  string
	}{
		{"should_open_a_sealed_value", c, sealedValue(t, c, sealMarker)},
		{"should_read_an_old_plain_value", c, sealMarker},
		{"should_read_a_plain_value_with_no_cipher", nil, sealMarker},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := fleet.FleetRowToModelForTest(tt.cipher, sqlcgen.Fleet{Backend: "plugin:x", Config: configJSON(t, "api_token", tt.value)})

			require.NoError(t, err)
			assert.Equal(t, sealMarker, f.Config["api_token"])
		})
	}
}

// An Agones config is never sealed by this release. A sealed value comes from
// an edit on an older release: it is not opened (the API returns an Agones
// config, so opening it would decrypt any frame that a caller puts in it),
// and its sealed text must not reach the plugin either.
func TestFleetRowToModel_should_blank_a_sealed_agones_value(t *testing.T) {
	c := testCipher(t)

	f, err := fleet.FleetRowToModelForTest(c, sqlcgen.Fleet{Backend: fleet.AgonesBackend, Config: configJSON(t, "fleet_name", sealedValue(t, c, sealMarker))})

	require.NoError(t, err)
	assert.Empty(t, f.Config["fleet_name"])
}

func TestFleetRowToModel_should_blank_an_agones_value_in_the_data_format(t *testing.T) {
	// Arrange
	data := testDataCipher(t)
	sealed, err := fleet.EncodeFleetConfigForTest(data, 2, 1, "plugin:x", map[string]string{"fleet_name": sealMarker})
	require.NoError(t, err)

	// Act: the value would open under this row, as a plugin value.
	f, err := fleet.FleetRowToModelForTest(data, sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: fleet.AgonesBackend, Config: sealed})

	// Assert
	require.NoError(t, err)
	assert.Empty(t, f.Config["fleet_name"])
}

func TestManagerAllocate_should_refuse_an_agones_fleet_with_a_value_in_the_data_format(t *testing.T) {
	// Arrange
	backend := &recordingBackend{fakeBackend: &fakeBackend{name: fleet.AgonesBackend}}
	row := sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: fleet.AgonesBackend, Config: configJSON(t, "fleet_name", "ggseal2:typed")}
	mgr := fleet.NewManager(newFakeStore(), rowFleetStore{cipher: testDataCipher(t), row: row}, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})

	// Act
	_, err := mgr.Allocate(context.Background(), sampleReq())

	// Assert
	assert.Equal(t, []any{true, true}, []any{errors.Is(err, fleet.ErrConfigNotOpened), backend.got == nil})
}

func TestConfigIsSecret_should_keep_both_agones_names_plain(t *testing.T) {
	got := []bool{fleet.ConfigIsSecret(fleet.AgonesBackend), fleet.ConfigIsSecret("agones"), fleet.ConfigIsSecret("plugin:x")}

	assert.Equal(t, []bool{false, false, true}, got)
}

func TestFleetRowToModel_should_keep_a_plain_value_of_an_old_agones_row(t *testing.T) {
	f, err := fleet.FleetRowToModelForTest(testDataCipher(t), sqlcgen.Fleet{ProjectID: 2, Backend: "agones", Config: configJSON(t, "fleet_name", "doomerang")})

	require.NoError(t, err)
	assert.Equal(t, "doomerang", f.Config["fleet_name"])
}

func TestFleetRowToModel_should_keep_a_plain_agones_value(t *testing.T) {
	f, err := fleet.FleetRowToModelForTest(testCipher(t), sqlcgen.Fleet{Backend: fleet.AgonesBackend, Config: configJSON(t, "fleet_name", "doomerang")})

	require.NoError(t, err)
	assert.Equal(t, "doomerang", f.Config["fleet_name"])
}

func TestManagerAllocate_should_refuse_an_agones_fleet_with_a_sealed_value(t *testing.T) {
	c := testCipher(t)
	backend := &recordingBackend{fakeBackend: &fakeBackend{name: fleet.AgonesBackend}}
	row := sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: fleet.AgonesBackend, Config: configJSON(t, "fleet_name", sealedValue(t, c, sealMarker))}
	mgr := fleet.NewManager(newFakeStore(), rowFleetStore{cipher: c, row: row}, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})

	_, err := mgr.Allocate(context.Background(), sampleReq())

	assert.ErrorIs(t, err, fleet.ErrConfigNotOpened)
	assert.Nil(t, backend.got)
}

func TestFleetRowToModel_should_not_return_a_plugin_value_that_does_not_open(t *testing.T) {
	c := testCipher(t)
	tests := []struct {
		name   string
		cipher *secretseal.Cipher
		value  string
	}{
		{"sealed_with_another_key", c, sealedValue(t, testCipher(t), sealMarker)},
		{"bad_frame", c, "ggseal1:%%%"},
		{"no_cipher", nil, sealedValue(t, c, sealMarker)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := fleet.FleetRowToModelForTest(tt.cipher, sqlcgen.Fleet{Backend: "plugin:x", Config: configJSON(t, "api_token", tt.value)})

			require.NoError(t, err)
			assert.Empty(t, f.Config["api_token"])
		})
	}
}

// rowFleetStore serves one stored row through the real row decode, so the
// manager sees what the Postgres store gives it.
type rowFleetStore struct {
	cipher *secretseal.Cipher
	row    sqlcgen.Fleet
}

func (s rowFleetStore) GetByID(context.Context, int64) (*fleet.Fleet, error) {
	return fleet.FleetRowToModelForTest(s.cipher, s.row)
}

func (s rowFleetStore) GetByName(context.Context, int64, string) (*fleet.Fleet, error) {
	return fleet.FleetRowToModelForTest(s.cipher, s.row)
}

func (s rowFleetStore) ListForProject(context.Context, int64) ([]*fleet.Fleet, error) {
	return nil, nil
}

func (s rowFleetStore) ListDeletedForProject(context.Context, int64) ([]*fleet.Fleet, error) {
	return nil, nil
}

type recordingBackend struct {
	*fakeBackend
	got map[string]string
}

func (b *recordingBackend) Allocate(_ context.Context, _ *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	b.got = req.Config
	return &fleet.Allocation{BackendRef: "ref-1", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
}

func TestManagerAllocate_should_give_the_plugin_the_plain_value_of_a_sealed_row(t *testing.T) {
	c := testCipher(t)
	sealed, err := fleet.EncodeFleetConfigForTest(c, 0, 0, "plugin:x", map[string]string{"api_token": sealMarker})
	require.NoError(t, err)
	backend := &recordingBackend{fakeBackend: &fakeBackend{name: "plugin:x"}}
	store := rowFleetStore{cipher: c, row: sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: "plugin:x", Config: sealed}}
	mgr := fleet.NewManager(newFakeStore(), store, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})

	_, err = mgr.Allocate(context.Background(), sampleReq())

	require.NoError(t, err)
	assert.Equal(t, sealMarker, backend.got["api_token"])
}

func TestManagerAllocate_should_refuse_a_plugin_value_that_does_not_open(t *testing.T) {
	c := testCipher(t)
	backend := &recordingBackend{fakeBackend: &fakeBackend{name: "plugin:x"}}
	row := sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: "plugin:x", Config: configJSON(t, "api_token", sealedValue(t, testCipher(t), sealMarker))}
	mgr := fleet.NewManager(newFakeStore(), rowFleetStore{cipher: c, row: row}, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})

	_, err := mgr.Allocate(context.Background(), sampleReq())

	assert.ErrorIs(t, err, fleet.ErrConfigNotOpened)
	assert.Nil(t, backend.got)
}

func TestManagerAllocate_should_give_the_plugin_a_frame_typed_as_a_value_unchanged(t *testing.T) {
	c := testCipher(t)
	frame := sealedValue(t, c, sealMarker)
	stored, err := fleet.EncodeFleetConfigForTest(c, 0, 0, "plugin:x", map[string]string{"api_token": frame})
	require.NoError(t, err)
	backend := &recordingBackend{fakeBackend: &fakeBackend{name: "plugin:x"}}
	row := sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: "plugin:x", Config: stored}
	mgr := fleet.NewManager(newFakeStore(), rowFleetStore{cipher: c, row: row}, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})

	_, err = mgr.Allocate(context.Background(), sampleReq())

	require.NoError(t, err)
	assert.Equal(t, frame, backend.got["api_token"])
}

type recordingCleaner struct {
	*fakeBackend
	called bool
}

func (b *recordingCleaner) CleanupResolution(context.Context, *fleet.Connection, int64, string, map[string]string) error {
	b.called = true
	return nil
}

func TestManagerDeallocate_should_not_clean_up_with_a_plugin_value_that_does_not_open(t *testing.T) {
	c := testCipher(t)
	store := newFakeStore()
	backend := &recordingCleaner{fakeBackend: &fakeBackend{name: "plugin:x"}}
	row := sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: "plugin:x", Config: configJSON(t, "api_token", sealedValue(t, testCipher(t), sealMarker))}
	mgr := fleet.NewManager(store, rowFleetStore{cipher: c, row: row}, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})
	req := sampleReq()
	req.Labels = map[string]string{"ggscale.dev/resolution-id": "mm_sealed"}
	id, _, err := store.InsertPending(t.Context(), req, backend.name, nil)
	require.NoError(t, err)
	store.allocations[id].RequestedAt = staleStart

	err = mgr.Deallocate(t.Context(), id)

	assert.Equal(t, []any{true, false}, []any{errors.Is(err, fleet.ErrConfigNotOpened), backend.called})
}
