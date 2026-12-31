package secretseal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dataCipher(t *testing.T) *Cipher {
	t.Helper()
	c, err := NewDataCipher(testKey(t))
	require.NoError(t, err)
	return c
}

func TestDataCipher_should_write_frames_of_the_data_version(t *testing.T) {
	// Act
	sealed, err := dataCipher(t).SealRow([]byte("value"), RowAD("t.c", "1"))

	// Assert
	require.NoError(t, err)
	assert.True(t, IsDataFrame(sealed))
}

func TestDataCipher_should_open_a_value_with_its_row(t *testing.T) {
	// Arrange
	c := dataCipher(t)
	sealed, err := c.SealRow([]byte("value"), RowAD("t.c", "1"))
	require.NoError(t, err)

	// Act
	plain, err := c.OpenRow(sealed, RowAD("t.c", "1"))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, "value", string(plain))
}

func TestDataCipher_should_refuse_a_value_of_another_row(t *testing.T) {
	// Arrange
	c := dataCipher(t)
	sealed, err := c.SealRow([]byte("value"), RowAD("t.c", "1"))
	require.NoError(t, err)

	// Act
	_, err = c.OpenRow(sealed, RowAD("t.c", "2"))

	// Assert
	assert.Error(t, err)
}

func TestDataCipher_should_refuse_a_legacy_frame(t *testing.T) {
	// Arrange
	key := testKey(t)
	legacy, err := NewCipherKeyring(key)
	require.NoError(t, err)
	sealed, err := legacy.Encrypt([]byte("value"))
	require.NoError(t, err)
	c, err := NewDataCipher(key)
	require.NoError(t, err)

	// Act
	_, err = c.OpenRow(sealed, nil)

	// Assert
	assert.Error(t, err)
}

func TestLegacyCipher_should_refuse_a_data_frame(t *testing.T) {
	// Arrange
	key := testKey(t)
	c, err := NewDataCipher(key)
	require.NoError(t, err)
	sealed, err := c.SealRow([]byte("value"), RowAD("t.c", "1"))
	require.NoError(t, err)
	legacy, err := NewCipherKeyring(key)
	require.NoError(t, err)

	// Act
	_, err = legacy.Decrypt(sealed)

	// Assert
	assert.Error(t, err)
}

func TestLegacyCipher_should_keep_the_old_frame_for_a_row(t *testing.T) {
	// Arrange
	legacy, err := NewCipherKeyring(testKey(t))
	require.NoError(t, err)

	// Act
	sealed, err := legacy.SealRow([]byte("value"), RowAD("t.c", "1"))
	require.NoError(t, err)
	plain, err := legacy.Decrypt(sealed)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, "value", string(plain))
}

func TestOpenCredential_should_refuse_a_plain_value_with_a_data_cipher(t *testing.T) {
	// Act
	_, err := dataCipher(t).OpenCredential([]byte("0123456789abcdef0123456789abcdef"), RowAD("t.c", "1"))

	// Assert
	assert.Error(t, err)
}

func TestOpenCredential_should_return_a_plain_value_with_a_legacy_cipher(t *testing.T) {
	// Arrange
	legacy, err := NewCipherKeyring(testKey(t))
	require.NoError(t, err)

	// Act
	got, err := legacy.OpenCredential([]byte("plain"), nil)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, "plain", string(got))
}

func TestOpenCredential_should_return_the_value_with_no_cipher(t *testing.T) {
	// Arrange
	var c *Cipher

	// Act
	got, err := c.OpenCredential([]byte("plain"), nil)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, "plain", string(got))
}

func TestRowAD_should_keep_parts_apart(t *testing.T) {
	// Act
	a := RowAD("t.c", "1", "2")
	b := RowAD("t.c", "12")

	// Assert
	assert.NotEqual(t, a, b)
}

func TestDataCipher_should_refuse_a_seal_with_no_row(t *testing.T) {
	// Act
	_, err := dataCipher(t).Encrypt([]byte("value"))

	// Assert
	assert.ErrorIs(t, err, ErrNoRow)
}

func TestDataCipher_should_refuse_an_open_with_no_row(t *testing.T) {
	// Arrange
	c := dataCipher(t)
	sealed, err := c.SealRow([]byte("value"), RowAD("t.c", "1"))
	require.NoError(t, err)

	// Act
	_, err = c.Decrypt(sealed)

	// Assert
	assert.ErrorIs(t, err, ErrNoRow)
}

func TestDataCipher_should_refuse_a_row_seal_with_empty_associated_data(t *testing.T) {
	for _, ad := range [][]byte{nil, {}} {
		// Act
		_, err := dataCipher(t).SealRow([]byte("value"), ad)

		// Assert
		assert.ErrorIs(t, err, ErrNoRow)
	}
}

func TestDataCipher_should_refuse_a_row_open_with_empty_associated_data(t *testing.T) {
	// Arrange
	c := dataCipher(t)
	sealed, err := c.SealRow([]byte("value"), RowAD("t.c", "1"))
	require.NoError(t, err)

	for _, ad := range [][]byte{nil, {}} {
		// Act
		_, err := c.OpenRow(sealed, ad)

		// Assert
		assert.ErrorIs(t, err, ErrNoRow)
	}
}

func TestCursorCipher_should_not_open_a_value_of_the_data_key(t *testing.T) {
	// Arrange
	c := dataCipher(t)
	sealed, err := c.SealRow([]byte("value"), RowAD("cursor"))
	require.NoError(t, err)

	// Act
	_, err = c.CursorCipher().OpenRow(sealed, RowAD("cursor"))

	// Assert
	assert.Error(t, err)
}

func TestCursorCipher_should_open_its_own_value(t *testing.T) {
	// Arrange
	cursor := dataCipher(t).CursorCipher()
	sealed, err := cursor.SealRow([]byte("value"), RowAD("cursor"))
	require.NoError(t, err)

	// Act
	plain, err := cursor.OpenRow(sealed, RowAD("cursor"))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, "value", string(plain))
}

func TestDataCipher_should_refuse_a_seal_with_empty_associated_data(t *testing.T) {
	for _, ad := range [][]byte{nil, {}} {
		// Act
		_, err := dataCipher(t).EncryptWithAD([]byte("value"), ad)

		// Assert
		assert.ErrorIs(t, err, ErrNoRow)
	}
}

func TestDataCipher_should_refuse_an_open_with_empty_associated_data(t *testing.T) {
	// Arrange
	c := dataCipher(t)
	sealed, err := c.SealRow([]byte("value"), RowAD("t.c", "1"))
	require.NoError(t, err)

	for _, ad := range [][]byte{nil, {}} {
		// Act
		_, err := c.DecryptWithAD(sealed, ad)

		// Assert
		assert.ErrorIs(t, err, ErrNoRow)
	}
}

func TestDataCipher_should_refuse_a_credential_open_with_empty_associated_data(t *testing.T) {
	// Arrange
	c := dataCipher(t)
	sealed, err := c.SealRow([]byte("value"), RowAD("t.c", "1"))
	require.NoError(t, err)

	for _, ad := range [][]byte{nil, {}} {
		// Act
		_, err := c.OpenCredential(sealed, ad)

		// Assert
		assert.ErrorIs(t, err, ErrNoRow)
	}
}

func TestOpenCredential_should_refuse_a_data_frame_with_a_legacy_cipher(t *testing.T) {
	// Arrange
	frame, err := dataCipher(t).SealRow([]byte("0123456789abcdef0123456789abcdef"), RowAD("t.c", "1"))
	require.NoError(t, err)
	legacy, err := NewCipherKeyring(testKey(t))
	require.NoError(t, err)

	// Act
	_, err = legacy.OpenCredential(frame, RowAD("t.c", "1"))

	// Assert
	assert.ErrorIs(t, err, ErrDataFrameWithoutDataKey)
}

func TestOpenCredential_should_refuse_a_data_frame_with_no_cipher(t *testing.T) {
	// Arrange
	frame, err := dataCipher(t).SealRow([]byte("0123456789abcdef0123456789abcdef"), RowAD("t.c", "1"))
	require.NoError(t, err)
	var c *Cipher

	// Act
	_, err = c.OpenCredential(frame, RowAD("t.c", "1"))

	// Assert
	assert.ErrorIs(t, err, ErrDataFrameWithoutDataKey)
}

func TestDecrypt_should_not_name_a_byte_of_a_value_of_another_version(t *testing.T) {
	// Arrange
	legacy, err := NewCipherKeyring(testKey(t))
	require.NoError(t, err)
	value := []byte("{this is a plain value of 32 b}")

	// Act
	_, err = legacy.Decrypt(value)

	// Assert
	assert.NotContains(t, err.Error(), "123")
}

func TestCursorCipher_should_be_the_same_cipher_without_a_data_key(t *testing.T) {
	// Arrange
	legacy, err := NewCipherKeyring(testKey(t))
	require.NoError(t, err)

	// Act
	got := legacy.CursorCipher()

	// Assert
	assert.Same(t, legacy, got)
}
