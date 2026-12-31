package twofactor

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretseal"
)

var testDataKey = bytes.Repeat([]byte{0x44}, 32)

func newDataCipher(t *testing.T) *Cipher {
	t.Helper()
	c, err := NewDataCipher(testDataKey)
	require.NoError(t, err)
	return c
}

func TestDataCipher_should_seal_a_secret_in_the_data_frame(t *testing.T) {
	// Act
	sealed, err := newDataCipher(t).EncryptFor([]byte("secret"), ControlPanelSecretAD(7))

	// Assert
	require.NoError(t, err)
	assert.True(t, secretseal.IsDataFrame(sealed))
}

func TestDataCipher_should_open_a_secret_of_the_same_user(t *testing.T) {
	// Arrange
	c := newDataCipher(t)
	sealed, err := c.EncryptFor([]byte("secret"), ControlPanelSecretAD(7))
	require.NoError(t, err)

	// Act
	plain, err := c.DecryptFor(sealed, ControlPanelSecretAD(7))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, "secret", string(plain))
}

func TestDataCipher_should_refuse_a_secret_of_another_user(t *testing.T) {
	// Arrange
	c := newDataCipher(t)
	sealed, err := c.EncryptFor([]byte("secret"), ControlPanelSecretAD(7))
	require.NoError(t, err)

	// Act
	_, err = c.DecryptFor(sealed, ControlPanelSecretAD(8))

	// Assert
	assert.Error(t, err)
}

func TestDataCipher_should_refuse_a_secret_of_another_player_account(t *testing.T) {
	// Arrange
	c := newDataCipher(t)
	sealed, err := c.EncryptFor([]byte("secret"), PlayerAccountSecretAD(uuid.MustParse("00000000-0000-0000-0000-000000000007")))
	require.NoError(t, err)

	// Act
	_, err = c.DecryptFor(sealed, PlayerAccountSecretAD(uuid.MustParse("00000000-0000-0000-0000-000000000008")))

	// Assert
	assert.Error(t, err)
}

func TestDataCipher_should_refuse_a_player_secret_as_a_control_panel_secret(t *testing.T) {
	// Arrange
	c := newDataCipher(t)
	id := uuid.MustParse("00000000-0000-0000-0000-000000000007")
	sealed, err := c.EncryptFor([]byte("secret"), PlayerAccountSecretAD(id))
	require.NoError(t, err)

	// Act
	_, err = c.DecryptFor(sealed, ControlPanelSecretAD(7))

	// Assert
	assert.Error(t, err)
}

func TestDataCipher_should_refuse_a_legacy_secret(t *testing.T) {
	// Arrange
	legacy, err := NewCipher(testHexKey)
	require.NoError(t, err)
	sealed, err := legacy.Encrypt([]byte("secret"))
	require.NoError(t, err)

	// Act
	_, err = newDataCipher(t).DecryptFor(sealed, ControlPanelSecretAD(7))

	// Assert
	assert.Error(t, err)
}

func TestDataCipher_should_derive_a_pending_key_from_the_data_key(t *testing.T) {
	// Arrange
	legacy, err := NewCipherKeyring(testDataKey)
	require.NoError(t, err)

	// Act
	key := newDataCipher(t).PendingKey()

	// Assert
	assert.Equal(t, []any{32, false}, []any{len(key), bytes.Equal(key, legacy.PendingKey())})
}

func TestLegacyCipher_should_keep_the_old_frame_for_EncryptFor(t *testing.T) {
	// Arrange
	legacy, err := NewCipher(testHexKey)
	require.NoError(t, err)

	// Act
	sealed, err := legacy.EncryptFor([]byte("secret"), ControlPanelSecretAD(7))
	require.NoError(t, err)
	plain, err := legacy.Decrypt(sealed)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, "secret", string(plain))
}

func TestConvertSecret(t *testing.T) {
	legacy, err := NewCipher(testHexKey)
	require.NoError(t, err)
	data := newDataCipher(t)
	ad := ControlPanelSecretAD(7)
	legacyFrame, err := legacy.Encrypt([]byte("secret"))
	require.NoError(t, err)
	dataFrame, err := data.EncryptFor([]byte("secret"), ad)
	require.NoError(t, err)

	t.Run("should_seal_a_legacy_secret_under_the_data_key", func(t *testing.T) {
		got, changed, err := ConvertSecret(legacy, data, legacyFrame, ad)

		require.NoError(t, err)
		plain, err := data.DecryptFor(got, ad)
		require.NoError(t, err)
		assert.Equal(t, []any{true, "secret"}, []any{changed, string(plain)})
	})
	t.Run("should_keep_a_secret_in_the_data_frame", func(t *testing.T) {
		got, changed, err := ConvertSecret(legacy, data, dataFrame, ad)

		require.NoError(t, err)
		assert.Equal(t, []any{false, dataFrame}, []any{changed, got})
	})
	t.Run("should_refuse_a_data_frame_of_another_row", func(t *testing.T) {
		_, _, err := ConvertSecret(legacy, data, dataFrame, ControlPanelSecretAD(8))

		assert.Error(t, err)
	})
	t.Run("should_refuse_a_data_frame_of_another_data_key", func(t *testing.T) {
		other, err := NewDataCipher(bytes.Repeat([]byte{0x45}, 32))
		require.NoError(t, err)

		_, _, err = ConvertSecret(legacy, other, dataFrame, ad)

		assert.Error(t, err)
	})
	t.Run("should_refuse_a_legacy_secret_with_no_legacy_key", func(t *testing.T) {
		_, _, err := ConvertSecret(nil, data, legacyFrame, ad)

		assert.Error(t, err)
	})
	t.Run("should_refuse_a_legacy_secret_that_no_legacy_key_opens", func(t *testing.T) {
		other, err := NewCipherKeyring(bytes.Repeat([]byte{0x55}, 32))
		require.NoError(t, err)

		_, _, err = ConvertSecret(other, data, legacyFrame, ad)

		assert.Error(t, err)
	})
	t.Run("should_refuse_a_value_that_is_no_frame", func(t *testing.T) {
		_, _, err := ConvertSecret(legacy, data, []byte("JBSWY3DPEHPK3PXP"), ad)

		assert.Error(t, err)
	})
}

// acceptStore accepts each step: a store with a fresh credential.
type acceptStore struct{ staleLockStore }

func (s *acceptStore) AcceptStep(context.Context, int64) (bool, error) { return true, nil }

func TestVerify_should_accept_a_code_of_a_secret_sealed_under_the_data_key(t *testing.T) {
	// Arrange
	c := newDataCipher(t)
	key, err := GenerateKey("ggscale", "user@example.com")
	require.NoError(t, err)
	secretEnc, err := c.EncryptFor([]byte(key.Secret()), ControlPanelSecretAD(7))
	require.NoError(t, err)
	now := time.Now()
	code, err := totp.GenerateCode(key.Secret(), now)
	require.NoError(t, err)
	store := &acceptStore{staleLockStore{now: now, snapshot: Credential{SecretEnc: secretEnc, SecretAD: ControlPanelSecretAD(7), Confirmed: true}}}

	// Act
	method, err := Verify(context.Background(), c, store, code, now, false)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, MethodTOTP, method)
}

func TestVerify_should_refuse_a_secret_sealed_for_another_user(t *testing.T) {
	// Arrange
	c := newDataCipher(t)
	key, err := GenerateKey("ggscale", "user@example.com")
	require.NoError(t, err)
	secretEnc, err := c.EncryptFor([]byte(key.Secret()), ControlPanelSecretAD(7))
	require.NoError(t, err)
	now := time.Now()
	code, err := totp.GenerateCode(key.Secret(), now)
	require.NoError(t, err)
	store := &acceptStore{staleLockStore{now: now, snapshot: Credential{SecretEnc: secretEnc, SecretAD: ControlPanelSecretAD(8), Confirmed: true}}}

	// Act
	_, err = Verify(context.Background(), c, store, code, now, false)

	// Assert
	assert.ErrorIs(t, err, ErrUnavailable)
}

func TestConvertSecret_should_keep_the_cause_when_no_legacy_key_opens_it(t *testing.T) {
	// Arrange
	legacy, err := NewCipher(testHexKey)
	require.NoError(t, err)
	sealed, err := legacy.Encrypt([]byte("secret"))
	require.NoError(t, err)
	other, err := NewCipherKeyring(bytes.Repeat([]byte{0x55}, 32))
	require.NoError(t, err)

	// Act
	_, _, err = ConvertSecret(other, newDataCipher(t), sealed, ControlPanelSecretAD(7))

	// Assert
	assert.ErrorContains(t, err, "message authentication failed")
}
