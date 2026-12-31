package projectadmin

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretseal"
)

const plainSteamKey = "0123456789abcdef0123456789abcdef"

func TestConvertSteamKey(t *testing.T) {
	legacy, err := secretseal.NewCipherKeyring(bytes.Repeat([]byte{0x31}, 32))
	require.NoError(t, err)
	data, err := secretseal.NewDataCipher(bytes.Repeat([]byte{0x32}, 32))
	require.NoError(t, err)
	legacyFrame, err := legacy.Encrypt([]byte(plainSteamKey))
	require.NoError(t, err)
	dataFrame, err := data.SealRow([]byte(plainSteamKey), SteamKeyAD(9))
	require.NoError(t, err)
	opens := func(t *testing.T, got []byte) string {
		t.Helper()
		plain, err := data.OpenRow(got, SteamKeyAD(9))
		require.NoError(t, err)
		return string(plain)
	}

	t.Run("should_seal_a_key_of_a_legacy_key_under_the_data_key", func(t *testing.T) {
		got, changed, err := ConvertSteamKey(legacy, data, 9, legacyFrame)

		require.NoError(t, err)
		assert.Equal(t, []any{true, plainSteamKey}, []any{changed, opens(t, got)})
	})
	t.Run("should_seal_a_plain_key_under_the_data_key", func(t *testing.T) {
		got, changed, err := ConvertSteamKey(nil, data, 9, []byte(plainSteamKey))

		require.NoError(t, err)
		assert.Equal(t, []any{true, plainSteamKey}, []any{changed, opens(t, got)})
	})
	t.Run("should_keep_a_key_in_the_data_frame", func(t *testing.T) {
		got, changed, err := ConvertSteamKey(legacy, data, 9, dataFrame)

		require.NoError(t, err)
		assert.Equal(t, []any{false, dataFrame}, []any{changed, got})
	})
	t.Run("should_refuse_a_key_in_the_data_frame_of_another_project", func(t *testing.T) {
		_, _, err := ConvertSteamKey(legacy, data, 10, dataFrame)

		assert.Error(t, err)
	})
	t.Run("should_refuse_a_legacy_frame_that_no_legacy_key_opens", func(t *testing.T) {
		_, _, err := ConvertSteamKey(nil, data, 9, legacyFrame)

		assert.Error(t, err)
	})
	t.Run("should_seal_a_plain_value_of_another_shape_as_it_is", func(t *testing.T) {
		got, changed, err := ConvertSteamKey(legacy, data, 9, []byte("not a key"))

		require.NoError(t, err)
		plain, err := data.OpenRow(got, SteamKeyAD(9))
		require.NoError(t, err)
		assert.Equal(t, []any{true, "not a key"}, []any{changed, string(plain)})
	})
	t.Run("should_refuse_a_value_with_the_legacy_version_byte_that_does_not_open", func(t *testing.T) {
		_, _, err := ConvertSteamKey(legacy, data, 9, append([]byte{1}, []byte("not a frame at all, too short?")...))

		assert.ErrorContains(t, err, "no legacy key opens it")
	})
	t.Run("should_refuse_a_value_with_the_data_version_byte_that_does_not_open", func(t *testing.T) {
		_, _, err := ConvertSteamKey(legacy, data, 9, append([]byte{2}, []byte("not a frame at all, too short?")...))

		assert.ErrorContains(t, err, "the data key does not open it")
	})
}

func TestOpenSteamKey_should_refuse_a_plain_key_with_the_data_cipher(t *testing.T) {
	// Arrange
	data, err := secretseal.NewDataCipher(bytes.Repeat([]byte{0x32}, 32))
	require.NoError(t, err)

	// Act
	_, err = OpenSteamKey(data, 9, []byte(plainSteamKey))

	// Assert
	assert.Error(t, err)
}

func TestOpenSteamKey_should_open_a_key_sealed_for_its_project(t *testing.T) {
	// Arrange
	data, err := secretseal.NewDataCipher(bytes.Repeat([]byte{0x32}, 32))
	require.NoError(t, err)
	sealed, err := SealSteamKey(data, 9, []byte(plainSteamKey))
	require.NoError(t, err)

	// Act
	got, err := OpenSteamKey(data, 9, sealed)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, plainSteamKey, string(got))
}

func TestOpenSteamKey_should_return_a_plain_key_with_no_cipher(t *testing.T) {
	// Act
	got, err := OpenSteamKey(nil, 9, []byte(plainSteamKey))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, plainSteamKey, string(got))
}

func TestOpenSteamKey_should_return_no_key_for_an_empty_value_with_the_data_cipher(t *testing.T) {
	// Arrange
	data, err := secretseal.NewDataCipher(bytes.Repeat([]byte{0x32}, 32))
	require.NoError(t, err)

	// Act
	got, err := OpenSteamKey(data, 9, nil)

	// Assert
	require.NoError(t, err)
	assert.Empty(t, got)
}
