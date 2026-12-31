//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretseal"
)

const testSecretName = "jwt_signing_key"

var plainSecret = bytes.Repeat([]byte{0x5a}, 32)

func TestOpenStore_should_write_a_key_check_row_sealed_under_the_root_key(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)

	// Act
	openStore(t, pool, keyring(t, rootKeyA))

	// Assert
	row, found := readRow(t, owner, secretseal.KeyCheckSecretName)
	require.True(t, found)
	_, err := keyring(t, rootKeyA).DecryptWithAD(row.ValueEnc, secretseal.ServerSecretAD(row.Name))
	assert.NoError(t, err)
}

func TestOpenStore_should_stop_a_host_with_another_key_before_any_other_write(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	seedRow(t, owner, "billing_handoff_key", plainSecret, nil)
	before := snapshot(t, owner)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyB))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrWrongRootKey)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestOpenStore_should_let_one_of_two_hosts_with_different_keys_start(t *testing.T) {
	// Arrange
	pool, _ := storeDB(t)
	keys := [][]byte{rootKeyA, rootKeyB}
	errs := make([]error, len(keys))
	var start, done sync.WaitGroup
	start.Add(1)

	// Act
	for i, key := range keys {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			_, errs[i] = secretseal.OpenStore(context.Background(), pool, keyring(t, key))
		}()
	}
	start.Done()
	done.Wait()

	// Assert
	started := 0
	for _, err := range errs {
		if err == nil {
			started++
		}
	}
	assert.Equal(t, 1, started)
}

func TestOpenStore_should_seal_a_plain_row_and_clear_its_value_to_null(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, nil)

	// Act
	openStore(t, pool, keyring(t, rootKeyA))

	// Assert
	var valueIsNull bool
	require.NoError(t, owner.QueryRow(context.Background(),
		`SELECT value IS NULL FROM server_secrets WHERE name = $1`, testSecretName).Scan(&valueIsNull))
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, []any{true, plainSecret}, []any{valueIsNull, openRow(t, rootKeyA, row)})
}

func TestOpenStore_should_seal_a_plain_row_once_when_starts_run_at_the_same_time(t *testing.T) {
	// Arrange: the starts race on the same plain row. A start whose write
	// changes no row reads the row again.
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, nil)
	const starts = 8
	got := make([][]byte, starts)
	errs := make([]error, starts)
	var start, done sync.WaitGroup
	start.Add(1)

	// Act
	for i := range starts {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			s, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))
			if err != nil {
				errs[i] = err
				return
			}
			got[i], errs[i] = s.Get(context.Background(), testSecretName)
		}()
	}
	start.Done()
	done.Wait()

	// Assert
	for i := range starts {
		require.NoError(t, errs[i])
		assert.Equal(t, plainSecret, got[i])
	}
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, []any{[]byte(nil), plainSecret}, []any{row.Value, openRow(t, rootKeyA, row)})
}

func TestOpenStore_should_clear_a_plain_value_that_has_a_sealed_copy(t *testing.T) {
	// Arrange: the state after a start that stopped between the seal and the
	// clear.
	pool, owner := storeDB(t)
	sealed := seal(t, rootKeyA, testSecretName, plainSecret)
	seedRow(t, owner, testSecretName, plainSecret, sealed)

	// Act
	openStore(t, pool, keyring(t, rootKeyA))

	// Assert
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, secretRow{Name: testSecretName, ValueEnc: sealed}, row)
}

func TestOpenStore_should_stop_when_no_key_opens_a_sealed_row(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	seedRow(t, owner, testSecretName, plainSecret, seal(t, rootKeyB, testSecretName, plainSecret))
	before := snapshot(t, owner)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrCannotOpen)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestOpenStore_should_change_nothing_without_a_root_key(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, nil)
	before := snapshot(t, owner)

	// Act
	s := openStore(t, pool, nil)
	got, err := s.Get(context.Background(), testSecretName)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, plainSecret, got)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestOpenStore_should_refuse_a_sealed_database_without_a_root_key(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	before := snapshot(t, owner)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, nil)

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrSealedWithoutKey)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestOpenStore_should_change_nothing_on_a_second_start_with_the_same_key(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, nil)
	first := openStore(t, pool, keyring(t, rootKeyA))
	_, err := first.Ensure(context.Background(), "billing_handoff_key", plainSecret)
	require.NoError(t, err)
	before := snapshot(t, owner)

	// Act
	second := openStore(t, pool, keyring(t, rootKeyA))
	_, err = second.Get(context.Background(), testSecretName)
	require.NoError(t, err)

	// Assert
	assert.Equal(t, before, snapshot(t, owner))
}

func TestOpenStore_should_open_rows_under_the_previous_key_and_seal_them_again(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, nil)
	openStore(t, pool, keyring(t, rootKeyA))

	// Act
	s := openStore(t, pool, keyring(t, rootKeyB, rootKeyA))
	got, err := s.Get(context.Background(), testSecretName)

	// Assert
	require.NoError(t, err)
	row, found := readRow(t, owner, testSecretName)
	require.True(t, found)
	assert.Equal(t, []any{plainSecret, plainSecret}, []any{got, openRow(t, rootKeyB, row)})
}

func TestGet_should_return_nil_when_the_row_does_not_exist(t *testing.T) {
	// Arrange
	pool, _ := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))

	// Act
	got, err := s.Get(context.Background(), testSecretName)

	// Assert
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestEnsure_should_store_a_new_secret_sealed_with_a_null_value(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))

	// Act
	got, err := s.Ensure(context.Background(), testSecretName, plainSecret)

	// Assert
	require.NoError(t, err)
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, [][]byte{plainSecret, nil, plainSecret}, [][]byte{got, row.Value, openRow(t, rootKeyA, row)})
}

func TestEnsure_should_store_a_plain_secret_without_a_root_key(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, nil)

	// Act
	_, err := s.Ensure(context.Background(), testSecretName, plainSecret)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []secretRow{{Name: testSecretName, Value: plainSecret}}, snapshot(t, owner))
}

func TestEnsure_should_return_an_error_and_generate_nothing_when_no_key_opens_the_row(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))
	seedRow(t, owner, testSecretName, nil, seal(t, rootKeyB, testSecretName, plainSecret))
	before := snapshot(t, owner)

	// Act
	_, err := s.Ensure(context.Background(), testSecretName, bytes.Repeat([]byte{0x01}, 32))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrCannotOpen)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestEnsure_should_refuse_a_row_with_no_value(t *testing.T) {
	cases := []struct {
		name  string
		value []byte
		root  *secretseal.Cipher
	}{
		{name: "null_value_with_a_root_key", value: nil, root: keyring(t, rootKeyA)},
		{name: "empty_value_with_a_root_key", value: []byte{}, root: keyring(t, rootKeyA)},
		{name: "null_value_without_a_root_key", value: nil},
		{name: "empty_value_without_a_root_key", value: []byte{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Arrange
			pool, owner := storeDB(t)
			s := openStore(t, pool, c.root)
			seedRow(t, owner, testSecretName, c.value, nil)
			before := snapshot(t, owner)

			// Act
			_, err := s.Ensure(context.Background(), testSecretName, plainSecret)

			// Assert
			assert.ErrorIs(t, err, secretseal.ErrNoValue)
			assert.Equal(t, before, snapshot(t, owner))
		})
	}
}

func TestEnsure_should_end_with_one_secret_when_two_starts_run_at_the_same_time(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	got := make([][]byte, 2)
	errs := make([]error, 2)
	var start, done sync.WaitGroup
	start.Add(1)

	// Act
	for i := range got {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			s, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))
			if err != nil {
				errs[i] = err
				return
			}
			got[i], errs[i] = s.Ensure(context.Background(), testSecretName, bytes.Repeat([]byte{byte(i + 1)}, 32))
		}()
	}
	start.Done()
	done.Wait()

	// Assert
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, [][]byte{got[0], got[0]}, [][]byte{got[1], openRow(t, rootKeyA, row)})
}

func TestServerSecretRows_should_not_let_the_server_role_delete_a_row(t *testing.T) {
	// Arrange
	_, owner := storeDB(t)
	var canDelete bool

	// Act
	err := owner.QueryRow(context.Background(),
		`SELECT has_table_privilege('ggscale_app', 'server_secrets', 'DELETE')`).Scan(&canDelete)

	// Assert
	require.NoError(t, err)
	assert.False(t, canDelete)
}

func TestSealServerSecret_should_not_write_over_a_row_that_changed_after_the_read(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, []byte("newer value"), nil)
	before := snapshot(t, owner)

	// Act
	changed, err := pool.SealServerSecret(context.Background(), testSecretName, plainSecret, seal(t, rootKeyA, testSecretName, plainSecret))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []any{false, before}, []any{changed, snapshot(t, owner)})
}

func TestClearServerSecretValue_should_not_clear_a_row_whose_sealed_copy_changed(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, seal(t, rootKeyA, testSecretName, plainSecret))
	before := snapshot(t, owner)

	// Act
	changed, err := pool.ClearServerSecretValue(context.Background(), testSecretName, seal(t, rootKeyA, testSecretName, plainSecret))

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []any{false, before}, []any{changed, snapshot(t, owner)})
}
