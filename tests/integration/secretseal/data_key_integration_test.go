//go:build integration

package secretseal_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretseal"
)

func TestLoadDataKey_should_generate_a_32_byte_key_when_the_row_is_missing(t *testing.T) {
	// Arrange
	pool, _ := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))

	// Act
	key, err := secretseal.LoadDataKey(context.Background(), s)

	// Assert
	require.NoError(t, err)
	assert.Len(t, key, 32)
}

func TestLoadDataKey_should_seal_the_key_under_the_root_key(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))

	// Act
	key, err := secretseal.LoadDataKey(context.Background(), s)
	require.NoError(t, err)

	// Assert
	row, ok := readRow(t, owner, secretseal.DataKeySecretName)
	require.True(t, ok)
	assert.Equal(t, []any{[]byte(nil), key}, []any{row.Value, openRow(t, rootKeyA, row)})
}

func TestLoadDataKey_should_return_the_same_key_at_the_next_start(t *testing.T) {
	// Arrange
	pool, _ := storeDB(t)
	first, err := secretseal.LoadDataKey(context.Background(), openStore(t, pool, keyring(t, rootKeyA)))
	require.NoError(t, err)

	// Act
	second, err := secretseal.LoadDataKey(context.Background(), openStore(t, pool, keyring(t, rootKeyA)))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

func TestLoadDataKey_should_refuse_a_store_with_no_root_key(t *testing.T) {
	// Arrange
	pool, _ := storeDB(t)

	// Act
	_, err := secretseal.LoadDataKey(context.Background(), plainStore(t, pool))

	// Assert
	assert.Error(t, err)
}

func TestOpenStore_should_refuse_a_stored_data_key_that_is_not_32_bytes(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, secretseal.DataKeySecretName, nil, seal(t, rootKeyA, secretseal.DataKeySecretName, []byte("short")))

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorContains(t, err, "stored data key has 5 bytes, want 32")
}

func TestLoadDataKey_should_refuse_a_stored_key_that_is_not_32_bytes(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `UPDATE server_secrets SET value_enc = $2 WHERE name = $1`,
		secretseal.DataKeySecretName, seal(t, rootKeyA, secretseal.DataKeySecretName, []byte("short")))
	require.NoError(t, err)

	// Act
	_, err = secretseal.LoadDataKey(context.Background(), s)

	// Assert
	assert.ErrorContains(t, err, "stored data key has 5 bytes, want 32")
}

func TestOpenStore_should_not_replace_a_data_key_that_does_not_open(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	sealed := seal(t, rootKeyB, secretseal.DataKeySecretName, rootKeyB)
	seedRow(t, owner, secretseal.DataKeySecretName, nil, sealed)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	require.ErrorIs(t, err, secretseal.ErrCannotOpen)
	row, _ := readRow(t, owner, secretseal.DataKeySecretName)
	assert.Equal(t, sealed, row.ValueEnc)
}

func TestLoadDataKey_should_give_two_hosts_that_start_together_the_same_key(t *testing.T) {
	// Arrange: an empty database and two starts at the same time.
	pool, _ := storeDB(t)
	first := openStore(t, pool, keyring(t, rootKeyA))
	second := openStore(t, pool, keyring(t, rootKeyA))
	keys := make(chan []byte, 2)
	errs := make(chan error, 2)
	start := make(chan struct{})
	for _, s := range []*secretseal.Store{first, second} {
		go func() {
			<-start
			key, err := secretseal.LoadDataKey(context.Background(), s)
			keys <- key
			errs <- err
		}()
	}

	// Act
	close(start)
	a, b := <-keys, <-keys

	// Assert
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	assert.Equal(t, a, b)
}
