package secretseal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecryptWithADFrom_should_tell_which_key_opened_the_value(t *testing.T) {
	// Arrange
	oldKey, newKey := testKey(t), testKey(t)
	oldCipher, err := NewCipherKeyring(oldKey)
	require.NoError(t, err)
	rotated, err := NewCipherKeyring(newKey, oldKey)
	require.NoError(t, err)
	underOld, err := oldCipher.EncryptWithAD([]byte("value"), []byte("row"))
	require.NoError(t, err)
	underNew, err := rotated.EncryptWithAD([]byte("value"), []byte("row"))
	require.NoError(t, err)

	// Act
	_, oldPrimary, oldErr := rotated.decryptWithADFrom(underOld, []byte("row"))
	_, newPrimary, newErr := rotated.decryptWithADFrom(underNew, []byte("row"))

	// Assert
	assert.Equal(t, []any{nil, false, nil, true}, []any{oldErr, oldPrimary, newErr, newPrimary})
}
