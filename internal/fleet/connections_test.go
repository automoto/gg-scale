package fleet_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/secretseal"
)

const connMarker = "tok-CONNMARKER-91c2"

func TestNewConnectionStore_should_refuse_a_cipher_that_is_not_the_data_cipher(t *testing.T) {
	tests := []struct {
		name   string
		cipher *secretseal.Cipher
	}{
		{"none", nil},
		{"legacy", testCipher(t)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := fleet.NewConnectionStore(nil, tt.cipher)

			assert.ErrorIs(t, err, fleet.ErrNoDataCipher)
		})
	}
}

func TestConnectionAD_should_bind_purpose_project_connection_and_field(t *testing.T) {
	got := fleet.ConnectionADForTest(2, 7, "service_account_token")

	assert.Equal(t, secretseal.RowAD("fleet_connections.credentials", "2", "7", "service_account_token"), got)
}

func TestSealCredentials_should_not_store_a_plain_value(t *testing.T) {
	raw, err := fleet.SealCredentialsForTest(testDataCipher(t), 2, 7, fleet.Secrets{"token": connMarker})

	require.NoError(t, err)
	assert.NotContains(t, string(raw), connMarker)
}

func TestSealCredentials_should_store_each_value_with_the_data_prefix(t *testing.T) {
	raw, err := fleet.SealCredentialsForTest(testDataCipher(t), 2, 7, fleet.Secrets{"token": connMarker})
	require.NoError(t, err)
	var stored map[string]string
	require.NoError(t, json.Unmarshal(raw, &stored))

	assert.True(t, strings.HasPrefix(stored["token"], "ggseal2:"))
}

func TestSealCredentials_should_store_an_empty_object_for_no_secrets(t *testing.T) {
	raw, err := fleet.SealCredentialsForTest(testDataCipher(t), 2, 7, nil)

	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(raw))
}

func TestSealCredentials_should_refuse_a_bad_field_key(t *testing.T) {
	for _, key := range []string{"", "Token", "1token", "to-ken", "to\x00ken", strings.Repeat("k", 65)} {
		t.Run(fmt.Sprintf("%q", key), func(t *testing.T) {
			_, err := fleet.SealCredentialsForTest(testDataCipher(t), 2, 7, fleet.Secrets{key: connMarker})

			assert.ErrorIs(t, err, fleet.ErrBadConnectionField)
		})
	}
}

func TestSealCredentials_should_refuse_an_id_that_is_not_set(t *testing.T) {
	for _, ids := range [][2]int64{{0, 7}, {2, 0}} {
		_, err := fleet.SealCredentialsForTest(testDataCipher(t), ids[0], ids[1], fleet.Secrets{"token": connMarker})

		assert.Error(t, err)
	}
}

func TestOpenCredentials_should_open_what_seal_stored(t *testing.T) {
	c := testDataCipher(t)
	raw, err := fleet.SealCredentialsForTest(c, 2, 7, fleet.Secrets{"token": connMarker, "key": "k2"})
	require.NoError(t, err)

	got, err := fleet.OpenCredentialsForTest(c, 2, 7, raw)

	require.NoError(t, err)
	assert.Equal(t, fleet.Secrets{"token": connMarker, "key": "k2"}, got)
}

// A stored value opens only for the project, connection and field it was
// sealed for. There is no second try with weaker associated data.
func TestOpenCredentials_should_refuse_a_value_bound_to_another_row(t *testing.T) {
	c := testDataCipher(t)
	tests := []struct {
		name                    string
		projectID, connectionID int64
		renameField             bool
	}{
		{"another_project", 3, 7, false},
		{"another_connection", 2, 8, false},
		{"another_field", 2, 7, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			raw, err := fleet.SealCredentialsForTest(c, 2, 7, fleet.Secrets{"token": connMarker})
			require.NoError(t, err)
			if tt.renameField {
				raw = bytes.Replace(raw, []byte(`"token"`), []byte(`"other"`), 1)
			}

			// Act
			got, err := fleet.OpenCredentialsForTest(c, tt.projectID, tt.connectionID, raw)

			// Assert
			assert.Equal(t, []any{true, fleet.Secrets(nil)}, []any{errors.Is(err, fleet.ErrCredentialsNotOpened), got})
		})
	}
}

func TestOpenCredentials_should_refuse_a_value_that_is_not_sealed_under_the_data_key(t *testing.T) {
	c := testDataCipher(t)
	legacy, err := testCipher(t).Encrypt([]byte(connMarker))
	require.NoError(t, err)
	tests := []struct {
		name, value string
	}{
		{"plain", connMarker},
		{"legacy_prefix", "ggseal1:" + b64(legacy)},
		{"data_prefix_not_base64", "ggseal2:%%%"},
		{"data_prefix_empty", "ggseal2:"},
		{"data_prefix_legacy_frame", "ggseal2:" + b64(legacy)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]string{"token": tt.value})
			require.NoError(t, err)

			got, err := fleet.OpenCredentialsForTest(c, 2, 7, raw)

			assert.Equal(t, []any{true, fleet.Secrets(nil)}, []any{errors.Is(err, fleet.ErrCredentialsNotOpened), got})
		})
	}
}

// The error of a value that does not open names the field key only, never a
// byte of the value.
func TestOpenCredentials_should_not_put_the_value_in_the_error(t *testing.T) {
	raw, err := json.Marshal(map[string]string{"token": connMarker})
	require.NoError(t, err)

	_, err = fleet.OpenCredentialsForTest(testDataCipher(t), 2, 7, raw)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), connMarker)
}

func TestOpenCredentials_should_refuse_a_column_that_is_not_an_object(t *testing.T) {
	_, err := fleet.OpenCredentialsForTest(testDataCipher(t), 2, 7, []byte(`["x"]`))

	assert.ErrorIs(t, err, fleet.ErrCredentialsNotOpened)
}

func TestSecrets_should_write_only_the_keys(t *testing.T) {
	s := fleet.Secrets{"token": connMarker, "api_key": connMarker}
	conn := fleet.Connection{ID: 7, ProjectID: 2, Plugin: "agones", Secrets: s}
	var logged bytes.Buffer
	textLog := slog.New(slog.NewTextHandler(&logged, nil))
	jsonLog := slog.New(slog.NewJSONHandler(&logged, nil))
	textLog.Info("conn", "conn", conn, "ptr", &conn, "secrets", s)
	jsonLog.Info("conn", "conn", conn, "ptr", &conn, "secrets", s)
	marshalled, err := json.Marshal(conn)
	require.NoError(t, err)
	tests := map[string]string{
		"v":         fmt.Sprintf("%v", conn),
		"plus_v":    fmt.Sprintf("%+v", conn),
		"sharp_v":   fmt.Sprintf("%#v", conn),
		"ptr_v":     fmt.Sprintf("%v", &conn),
		"ptr_plusv": fmt.Sprintf("%+v", &conn),
		"s":         fmt.Sprintf("%s", s),
		"q":         fmt.Sprintf("%q", s),
		"x":         fmt.Sprintf("%x", s),
		"slog":      logged.String(),
		"json":      string(marshalled),
		"error":     fmt.Errorf("wrapped: %v", conn).Error(),
	}
	for name, out := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, []bool{false, true}, []bool{strings.Contains(out, connMarker), strings.Contains(out, "token")})
		})
	}
}

func TestConnection_read_from_a_row_should_not_print_the_sealed_column(t *testing.T) {
	// Arrange
	stored, err := fleet.SealCredentialsForTest(testDataCipher(t), 2, 7, fleet.Secrets{"token": connMarker})
	require.NoError(t, err)
	conn, err := fleet.ConnectionRowToModelForTest(sqlcgen.FleetConnection{ID: 7, ProjectID: 2, Plugin: "agones", Settings: []byte("{}"), Credentials: stored})
	require.NoError(t, err)
	var logged bytes.Buffer
	slog.New(slog.NewTextHandler(&logged, nil)).Info("conn", "conn", conn, "value", *conn)
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("conn", "conn", conn, "value", *conn)
	marshalled, err := json.Marshal(conn)
	require.NoError(t, err)
	out := strings.Join([]string{
		fmt.Sprintf("%v", conn), fmt.Sprintf("%+v", conn), fmt.Sprintf("%#v", conn),
		fmt.Sprintf("%v", *conn), fmt.Sprintf("%+v", *conn), fmt.Sprintf("%#v", *conn),
		logged.String(), string(marshalled),
	}, "\n")

	// Act
	leaks := []bool{
		strings.Contains(out, fmt.Sprintf("%d", stored)),
		strings.Contains(out, fmt.Sprintf("%x", stored)),
		strings.Contains(out, "ggseal2:"),
	}

	// Assert
	assert.Equal(t, []bool{false, false, false}, leaks)
}

func b64(frame []byte) string { return base64.StdEncoding.EncodeToString(frame) }

// A deleted connection has no credentials. Open must say so, so that no
// call goes to a plugin with empty credentials, where a plugin could fall
// back to the credentials of its platform cluster.
func TestConnectionStore_Open_should_refuse_a_deleted_connection(t *testing.T) {
	store, err := fleet.NewConnectionStore(nil, testDataCipher(t))
	require.NoError(t, err)
	deleted := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	conn, err := fleet.ConnectionRowToModelForTest(sqlcgen.FleetConnection{ID: 7, ProjectID: 2, Plugin: "agones", Settings: []byte("{}"), Credentials: []byte("{}"), DeletedAt: deleted})
	require.NoError(t, err)

	err = store.Open(conn)

	assert.Equal(t, []any{true, true, fleet.Secrets(nil)},
		[]any{errors.Is(err, fleet.ErrConnectionDeleted), errors.Is(err, fleet.ErrConnectionNotFound), conn.Secrets})
}

// Only the full associated data opens a value: a fallback open with weaker
// or other associated data must not exist.
func TestOpenCredentials_should_refuse_a_value_sealed_under_weaker_associated_data(t *testing.T) {
	const purpose = "fleet_connections.credentials"
	cases := map[string][]byte{
		"no field":         secretseal.RowAD(purpose, "2", "7"),
		"no connection id": secretseal.RowAD(purpose, "2", "token"),
		"no project id":    secretseal.RowAD(purpose, "7", "token"),
		"purpose only":     secretseal.RowAD(purpose),
		"another purpose":  secretseal.RowAD("fleets.config", "2", "7", "token"),
		"empty connection": secretseal.RowAD(purpose, "2", "", "token"),
	}
	c := testDataCipher(t)
	for name, ad := range cases {
		t.Run(name, func(t *testing.T) {
			frame, err := c.EncryptWithAD([]byte(connMarker), ad)
			require.NoError(t, err)
			raw, err := json.Marshal(map[string]string{"token": "ggseal2:" + b64(frame)})
			require.NoError(t, err)

			got, err := fleet.OpenCredentialsForTest(c, 2, 7, raw)

			assert.Equal(t, []any{true, fleet.Secrets(nil)}, []any{errors.Is(err, fleet.ErrCredentialsNotOpened), got})
		})
	}
}

func TestSecrets_Keys_should_be_sorted(t *testing.T) {
	assert.Equal(t, []string{"a", "b"}, fleet.Secrets{"b": "1", "a": "2"}.Keys())
}
