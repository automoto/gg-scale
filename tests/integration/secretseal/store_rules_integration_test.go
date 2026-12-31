//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/secretseal"
)

func TestOpenStore_should_stop_when_the_sealed_copy_of_another_row_is_copied_in(t *testing.T) {
	// Arrange: the key check value is public and has the size of a key.
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	check, _ := readRow(t, owner, secretseal.KeyCheckSecretName)
	seedRow(t, owner, testSecretName, nil, check.ValueEnc)
	before := snapshot(t, owner)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrCannotOpen)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestOpenStore_should_write_the_conversion_marker_after_the_rows_are_sealed(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, nil)

	// Act
	openStore(t, pool, keyring(t, rootKeyA))

	// Assert
	marker, found := readRow(t, owner, secretseal.ConversionMarkerName)
	require.True(t, found)
	assert.NotEmpty(t, openRow(t, rootKeyA, marker))
}

func TestOpenStore_should_stop_on_a_plain_only_row_after_the_conversion(t *testing.T) {
	// Arrange: a writer replaced a sealed row with a plain value of its choice.
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	seedRow(t, owner, testSecretName, plainSecret, nil)
	before := snapshot(t, owner)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrPlainAfterConversion)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestOpenStore_should_name_the_row_and_the_fix_for_a_plain_only_row(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	seedRow(t, owner, testSecretName, plainSecret, nil)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorContains(t, err, "row "+testSecretName+": an operator must remove or correct the row by hand")
}

func TestGet_should_refuse_a_plain_only_row_after_the_conversion(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))
	seedRow(t, owner, testSecretName, plainSecret, nil)
	before := snapshot(t, owner)

	// Act
	_, err := s.Get(context.Background(), testSecretName)

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrPlainAfterConversion)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestOpenStore_should_still_clear_a_crash_state_row_after_the_conversion(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	sealed := seal(t, rootKeyA, testSecretName, plainSecret)
	seedRow(t, owner, testSecretName, plainSecret, sealed)

	// Act
	openStore(t, pool, keyring(t, rootKeyA))

	// Assert
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, secretRow{Name: testSecretName, ValueEnc: sealed}, row)
}

func TestOpenStore_should_finish_a_conversion_that_stopped_before_the_marker(t *testing.T) {
	// Arrange: the rows are sealed, and the start stopped before the marker.
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `DELETE FROM server_secrets WHERE name = $1`, secretseal.ConversionMarkerName)
	require.NoError(t, err)
	seedRow(t, owner, testSecretName, plainSecret, nil)

	// Act
	openStore(t, pool, keyring(t, rootKeyA))

	// Assert
	_, markerFound := readRow(t, owner, secretseal.ConversionMarkerName)
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, []any{true, []byte(nil), plainSecret}, []any{markerFound, row.Value, openRow(t, rootKeyA, row)})
}

func TestOpenStore_should_stop_when_the_marker_does_not_open(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `UPDATE server_secrets SET value_enc = $2 WHERE name = $1`,
		secretseal.ConversionMarkerName, seal(t, rootKeyB, secretseal.ConversionMarkerName, plainSecret))
	require.NoError(t, err)
	before := snapshot(t, owner)

	// Act
	_, err = secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrCannotOpen)
	assert.Equal(t, before, snapshot(t, owner))
}

func TestEnsure_should_store_a_missing_row_after_the_conversion(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))

	// Act
	got, err := s.Ensure(context.Background(), testSecretName, plainSecret)

	// Assert
	require.NoError(t, err)
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, []any{plainSecret, plainSecret}, []any{got, openRow(t, rootKeyA, row)})
}

// waitForLockWait returns when a session of the database waits on a row lock.
func waitForLockWait(t *testing.T, owner *pgxpool.Pool) {
	t.Helper()
	for range 400 {
		var n int
		require.NoError(t, owner.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
		if n > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("no session waited on the row lock")
}

func TestOpenStore_should_use_the_value_that_won_when_the_row_changes_after_the_read(t *testing.T) {
	// Arrange: a transaction changes the row and holds its lock. The start
	// reads the old committed value, and its compare waits on the lock.
	pool, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, nil)
	newer := bytes.Repeat([]byte{0x77}, 32)
	ctx := context.Background()
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	// Runs before the pools close, so a failed wait does not hang the test.
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `UPDATE server_secrets SET value = $2 WHERE name = $1`, testSecretName, newer)
	require.NoError(t, err)
	type result struct {
		store *secretseal.Store
		err   error
	}
	done := make(chan result, 1)

	// Act
	go func() {
		s, err := secretseal.OpenStore(ctx, pool, keyring(t, rootKeyA))
		done <- result{s, err}
	}()
	waitForLockWait(t, owner)
	require.NoError(t, tx.Commit(ctx))
	res := <-done

	// Assert
	require.NoError(t, res.err)
	got, err := res.store.Get(ctx, testSecretName)
	require.NoError(t, err)
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, []any{newer, newer, []byte(nil)}, []any{got, openRow(t, rootKeyA, row), row.Value})
}

func TestGet_should_use_the_sealed_copy_that_won_when_it_changes_before_the_clear(t *testing.T) {
	// Arrange: a crash state row. A transaction replaces the sealed copy and
	// holds the lock while the store reads the old copy.
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))
	seedRow(t, owner, testSecretName, plainSecret, seal(t, rootKeyA, testSecretName, plainSecret))
	newer := bytes.Repeat([]byte{0x77}, 32)
	ctx := context.Background()
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	// Runs before the pools close, so a failed wait does not hang the test.
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `UPDATE server_secrets SET value_enc = $2 WHERE name = $1`,
		testSecretName, seal(t, rootKeyA, testSecretName, newer))
	require.NoError(t, err)
	type result struct {
		value []byte
		err   error
	}
	done := make(chan result, 1)

	// Act
	go func() {
		v, err := s.Get(ctx, testSecretName)
		done <- result{v, err}
	}()
	waitForLockWait(t, owner)
	require.NoError(t, tx.Commit(ctx))
	res := <-done

	// Assert
	require.NoError(t, res.err)
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, []any{newer, []byte(nil)}, []any{res.value, row.Value})
}

func TestOpenStore_should_stop_and_write_nothing_when_each_compare_loses(t *testing.T) {
	// Arrange: a trigger skips each update, so each compare changes 0 rows.
	pool, owner := storeDB(t)
	ctx := context.Background()
	_, err := owner.Exec(ctx, `
		CREATE FUNCTION skip_server_secret_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
		CREATE TRIGGER skip_server_secret_update BEFORE UPDATE ON server_secrets
			FOR EACH ROW EXECUTE FUNCTION skip_server_secret_update();`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = owner.Exec(context.Background(), `
			DROP TRIGGER IF EXISTS skip_server_secret_update ON server_secrets;
			DROP FUNCTION IF EXISTS skip_server_secret_update();`)
	})
	seedRow(t, owner, testSecretName, plainSecret, nil)

	// Act
	_, err = secretseal.OpenStore(ctx, pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorContains(t, err, "row "+testSecretName+" changed during each of 5 reads")
	row, _ := readRow(t, owner, testSecretName)
	assert.Equal(t, secretRow{Name: testSecretName, Value: plainSecret}, row)
}

func TestGet_should_refuse_a_sealed_row_without_a_root_key(t *testing.T) {
	// Arrange: no key check row, so the start with no key passes its check.
	pool, owner := storeDB(t)
	s := openStore(t, pool, nil)
	seedRow(t, owner, testSecretName, nil, seal(t, rootKeyA, testSecretName, plainSecret))

	// Act
	_, err := s.Get(context.Background(), testSecretName)

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrSealedWithoutKey)
}

func TestOpenStore_should_stop_when_the_key_check_row_opens_to_another_value(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, secretseal.KeyCheckSecretName, nil, seal(t, rootKeyA, secretseal.KeyCheckSecretName, plainSecret))

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrWrongRootKey)
}

func TestOpenStore_should_stop_when_the_key_check_row_has_no_sealed_copy(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	seedRow(t, owner, secretseal.KeyCheckSecretName, plainSecret, nil)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrNoValue)
}

func TestOpenStore_should_stop_on_a_marker_with_no_sealed_value(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `UPDATE server_secrets SET value_enc = NULL WHERE name = $1`, secretseal.ConversionMarkerName)
	require.NoError(t, err)

	// Act
	_, err = secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrNoValue)
}
