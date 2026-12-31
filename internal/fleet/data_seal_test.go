package fleet_test

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/secretseal"
)

func testDataCipher(t *testing.T) *secretseal.Cipher {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	c, err := secretseal.NewDataCipher(key)
	require.NoError(t, err)
	return c
}

func storedValue(t *testing.T, raw []byte, key string) string {
	t.Helper()
	var m map[string]string
	require.NoError(t, json.Unmarshal(raw, &m))
	return m[key]
}

func TestEncodeFleetConfig_should_seal_a_plugin_value_in_the_data_format(t *testing.T) {
	// Act
	raw, err := fleet.EncodeFleetConfigForTest(testDataCipher(t), 5, "plugin:x", map[string]string{"api_token": sealMarker})

	// Assert
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(storedValue(t, raw, "api_token"), "ggseal2:"))
}

func TestFleetRowToModel_should_open_a_data_value_of_its_project(t *testing.T) {
	// Arrange
	c := testDataCipher(t)
	raw, err := fleet.EncodeFleetConfigForTest(c, 5, "plugin:x", map[string]string{"api_token": sealMarker})
	require.NoError(t, err)

	// Act
	f, err := fleet.FleetRowToModelForTest(c, sqlcgen.Fleet{ProjectID: 5, Backend: "plugin:x", Config: raw})

	// Assert
	require.NoError(t, err)
	assert.Equal(t, sealMarker, f.Config["api_token"])
}

func TestFleetRowToModel_should_not_return_a_value_that_the_data_cipher_refuses(t *testing.T) {
	c := testDataCipher(t)
	legacy := testCipher(t)
	otherProject, err := fleet.EncodeFleetConfigForTest(c, 6, "plugin:x", map[string]string{"api_token": sealMarker})
	require.NoError(t, err)
	otherKey, err := fleet.EncodeFleetConfigForTest(c, 5, "plugin:x", map[string]string{"other": sealMarker})
	require.NoError(t, err)
	tests := []struct {
		name  string
		value string
	}{
		{"of_another_project", storedValue(t, otherProject, "api_token")},
		{"of_another_config_key", storedValue(t, otherKey, "other")},
		{"plain", sealMarker},
		{"legacy_frame", sealedValue(t, legacy, sealMarker)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			f, err := fleet.FleetRowToModelForTest(c, sqlcgen.Fleet{ProjectID: 5, Backend: "plugin:x", Config: configJSON(t, "api_token", tt.value)})

			// Assert
			require.NoError(t, err)
			assert.Empty(t, f.Config["api_token"])
		})
	}
}

func TestFleetRowToModel_should_not_return_a_data_value_as_plain_with_a_legacy_cipher(t *testing.T) {
	// Arrange
	raw, err := fleet.EncodeFleetConfigForTest(testDataCipher(t), 5, "plugin:x", map[string]string{"api_token": sealMarker})
	require.NoError(t, err)

	// Act
	f, err := fleet.FleetRowToModelForTest(testCipher(t), sqlcgen.Fleet{ProjectID: 5, Backend: "plugin:x", Config: raw})

	// Assert
	require.NoError(t, err)
	assert.Empty(t, f.Config["api_token"])
}

func TestConvertConfig(t *testing.T) {
	legacy := testCipher(t)
	data := testDataCipher(t)
	opened := func(t *testing.T, raw []byte) string {
		t.Helper()
		f, err := fleet.FleetRowToModelForTest(data, sqlcgen.Fleet{ProjectID: 5, Backend: "plugin:x", Config: raw})
		require.NoError(t, err)
		return f.Config["api_token"]
	}

	t.Run("should_seal_a_legacy_value_under_the_data_key", func(t *testing.T) {
		got, changed, err := fleet.ConvertConfig(legacy, data, 5, "plugin:x", configJSON(t, "api_token", sealedValue(t, legacy, sealMarker)))

		require.NoError(t, err)
		assert.Equal(t, []any{true, sealMarker}, []any{changed, opened(t, got)})
	})
	t.Run("should_seal_a_plain_value_under_the_data_key", func(t *testing.T) {
		got, changed, err := fleet.ConvertConfig(nil, data, 5, "plugin:x", configJSON(t, "api_token", sealMarker))

		require.NoError(t, err)
		assert.Equal(t, []any{true, sealMarker}, []any{changed, opened(t, got)})
	})
	t.Run("should_keep_a_config_in_the_data_format", func(t *testing.T) {
		raw, err := fleet.EncodeFleetConfigForTest(data, 5, "plugin:x", map[string]string{"api_token": sealMarker})
		require.NoError(t, err)

		got, changed, err := fleet.ConvertConfig(legacy, data, 5, "plugin:x", raw)

		require.NoError(t, err)
		assert.Equal(t, []any{false, raw}, []any{changed, got})
	})
	t.Run("should_keep_an_agones_config", func(t *testing.T) {
		raw := configJSON(t, "fleet_name", sealMarker)

		got, changed, err := fleet.ConvertConfig(legacy, data, 5, fleet.AgonesBackend, raw)

		require.NoError(t, err)
		assert.Equal(t, []any{false, raw}, []any{changed, got})
	})
	t.Run("should_refuse_a_legacy_value_that_no_legacy_key_opens", func(t *testing.T) {
		_, _, err := fleet.ConvertConfig(testCipher(t), data, 5, "plugin:x", configJSON(t, "api_token", sealedValue(t, legacy, sealMarker)))

		assert.Error(t, err)
	})
	t.Run("should_refuse_a_data_value_of_another_project", func(t *testing.T) {
		raw, err := fleet.EncodeFleetConfigForTest(data, 6, "plugin:x", map[string]string{"api_token": sealMarker})
		require.NoError(t, err)

		_, _, err = fleet.ConvertConfig(legacy, data, 5, "plugin:x", raw)

		assert.Error(t, err)
	})
}

// A host of the previous release reads a value in the data format as plain
// text and seals that text again under the legacy key. The conversion keeps
// the inner value only when it opens under the row data of this value.
func TestConvertConfig_should_repair_only_a_value_of_its_own_row_that_an_old_host_sealed_again(t *testing.T) {
	legacy := testCipher(t)
	data := testDataCipher(t)
	inner := func(t *testing.T, projectID int64, key string) string {
		t.Helper()
		raw, err := fleet.EncodeFleetConfigForTest(data, projectID, "plugin:x", map[string]string{key: sealMarker})
		require.NoError(t, err)
		return storedValue(t, raw, key)
	}
	ownRow := inner(t, 5, "api_token")
	otherProject := inner(t, 6, "api_token")
	otherKey := inner(t, 5, "other_key")
	cases := []struct {
		name   string
		text   string
		opened string
	}{
		{"should_keep_the_inner_value_of_its_own_row", ownRow, sealMarker},
		{"should_keep_typed_text_with_the_data_prefix_as_text", "ggseal2:typed-by-a-tenant", "ggseal2:typed-by-a-tenant"},
		{"should_not_take_the_inner_value_of_another_project", otherProject, otherProject},
		{"should_not_take_the_inner_value_of_another_config_key", otherKey, otherKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			raw := configJSON(t, "api_token", sealedValue(t, legacy, tc.text))

			// Act
			got, _, err := fleet.ConvertConfig(legacy, data, 5, "plugin:x", raw)

			// Assert
			require.NoError(t, err)
			f, err := fleet.FleetRowToModelForTest(data, sqlcgen.Fleet{ProjectID: 5, Backend: "plugin:x", Config: got})
			require.NoError(t, err)
			assert.Equal(t, tc.opened, f.Config["api_token"])
		})
	}
}

// The config keys are typed by a tenant, so a cause names the class of the
// fault and no key.
func TestConvertConfig_should_report_a_value_that_is_not_a_string_by_its_class(t *testing.T) {
	// Act
	_, _, err := fleet.ConvertConfig(testCipher(t), testDataCipher(t), 5, "plugin:x", []byte(`{"tenant_typed_key": 7}`))

	// Assert
	assert.EqualError(t, err, "fleet: decode config: a value is not a string")
}

func TestConvertConfig_should_report_a_config_that_is_not_an_object_by_its_class(t *testing.T) {
	// Act
	_, _, err := fleet.ConvertConfig(testCipher(t), testDataCipher(t), 5, "plugin:x", []byte(`["tenant_typed_text"]`))

	// Assert
	assert.EqualError(t, err, "fleet: decode config: not a JSON object")
}

func TestConvertConfig_should_not_name_the_config_key_of_a_value_that_does_not_open(t *testing.T) {
	for _, value := range []string{
		sealedValue(t, testCipher(t), sealMarker),
		"ggseal1:" + base64.StdEncoding.EncodeToString([]byte("not a frame of any key")),
	} {
		// Act
		_, _, err := fleet.ConvertConfig(testCipher(t), testDataCipher(t), 5, "plugin:x", configJSON(t, "tenant_typed_key", value))

		// Assert
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "tenant_typed_key")
	}
}

func TestConvertConfig_should_keep_the_cause_of_a_value_that_does_not_open(t *testing.T) {
	// Act
	_, _, err := fleet.ConvertConfig(testCipher(t), testDataCipher(t), 5, "plugin:x", configJSON(t, "api_token", sealedValue(t, testCipher(t), sealMarker)))

	// Assert
	assert.ErrorContains(t, err, "message authentication failed")
}

func TestConvertConfig_should_keep_an_agones_value_that_looks_sealed(t *testing.T) {
	for _, backend := range []string{fleet.AgonesBackend, "agones"} {
		for _, value := range []string{"plain-name", "ggseal1:typed-by-a-tenant", "ggseal2:typed-by-a-tenant"} {
			t.Run(backend+"/"+value, func(t *testing.T) {
				// Arrange
				raw := configJSON(t, "fleet_name", value)

				// Act
				got, changed, err := fleet.ConvertConfig(testCipher(t), testDataCipher(t), 5, backend, raw)

				// Assert
				require.NoError(t, err)
				assert.Equal(t, []any{false, raw}, []any{changed, got})
			})
		}
	}
}
