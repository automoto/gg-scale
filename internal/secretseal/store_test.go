package secretseal

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRootKeyring_should_return_nil_when_no_key_is_set(t *testing.T) {
	// Act
	c, err := RootKeyring("", "")

	// Assert
	require.NoError(t, err)
	assert.Nil(t, c)
}

func TestRootKeyring_should_open_a_value_sealed_under_the_previous_key(t *testing.T) {
	// Arrange
	previous := strings.Repeat("cd", 32)
	old, err := RootKeyring(previous, "")
	require.NoError(t, err)
	sealed, err := old.Encrypt([]byte("value"))
	require.NoError(t, err)
	c, err := RootKeyring(strings.Repeat("ab", 32), previous)
	require.NoError(t, err)

	// Act
	plain, err := c.Decrypt(sealed)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, "value", string(plain))
}

func TestRootKeyring_should_seal_under_the_new_key_only(t *testing.T) {
	// Arrange
	previous := strings.Repeat("cd", 32)
	c, err := RootKeyring(strings.Repeat("ab", 32), previous)
	require.NoError(t, err)
	sealed, err := c.Encrypt([]byte("value"))
	require.NoError(t, err)
	old, err := RootKeyring(previous, "")
	require.NoError(t, err)

	// Act
	_, err = old.Decrypt(sealed)

	// Assert
	assert.Error(t, err)
}

func TestRootKeyring_should_not_put_a_character_of_a_bad_key_in_the_error(t *testing.T) {
	// Act
	_, err := RootKeyring(strings.Repeat("zq", 32), "")

	// Assert
	assert.EqualError(t, err, "SERVER_ENC_KEY: must be 64 hex characters (32 bytes)")
}
