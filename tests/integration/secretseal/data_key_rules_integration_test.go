//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// plantedKey is a data key that a writer with no root key chose.
var plantedKey = bytes.Repeat([]byte{0x41}, 32)

// execAsApp runs one statement with the rights of ggscale_app only, as a
// writer that has the database password of the server and no root key.
func execAsApp(t *testing.T, pool *db.Pool, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}))
}

func plantDataKey(t *testing.T, pool *db.Pool) {
	t.Helper()
	execAsApp(t, pool, `INSERT INTO server_secrets (name, value) VALUES ($1, $2)`, secretseal.DataKeySecretName, plantedKey)
}

// withoutKeyCheck drops the key check row, which each start with a root key
// writes first.
func withoutKeyCheck(rows []secretRow) []secretRow {
	out := make([]secretRow, 0, len(rows))
	for _, r := range rows {
		if r.Name != secretseal.KeyCheckSecretName {
			out = append(out, r)
		}
	}
	return out
}

func TestOpenStore_should_stop_on_a_plain_data_key_row_at_the_first_start(t *testing.T) {
	// Arrange
	pool, _ := storeDB(t)
	plantDataKey(t, pool)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrPlainDataKey)
}

func TestOpenStore_should_name_the_row_and_the_fix_for_a_plain_data_key_row(t *testing.T) {
	// Arrange
	pool, _ := storeDB(t)
	plantDataKey(t, pool)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorContains(t, err, "row "+secretseal.DataKeySecretName+": the server never writes this row plain")
}

func TestOpenStore_should_say_to_delete_a_plain_data_key_row_before_the_conversion(t *testing.T) {
	// Arrange
	pool, _ := storeDB(t)
	plantDataKey(t, pool)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorContains(t, err, "delete the row as the migration role before the next start")
}

// After the conversion the sealed values need the data key that the row had,
// so a delete is the wrong repair: the next start would stop with
// ErrDataKeyMissing.
func TestOpenStore_should_say_to_restore_a_data_key_row_made_plain_after_the_conversion(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `UPDATE server_secrets SET value = $2, value_enc = NULL WHERE name = $1`,
		secretseal.DataKeySecretName, plantedKey)
	require.NoError(t, err)

	// Act
	_, err = secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorContains(t, err, "restore the row from a backup")
}

func TestOpenStore_should_not_say_to_delete_a_data_key_row_made_plain_after_the_conversion(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `UPDATE server_secrets SET value = $2, value_enc = NULL WHERE name = $1`,
		secretseal.DataKeySecretName, plantedKey)
	require.NoError(t, err)

	// Act
	_, err = secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	require.ErrorIs(t, err, secretseal.ErrPlainDataKey)
	assert.NotContains(t, err.Error(), "delete the row")
}

func TestOpenStore_should_change_no_other_row_when_a_plain_data_key_row_stops_the_start(t *testing.T) {
	// Arrange: plain legacy rows sort before and after the name of the data
	// key row.
	pool, owner := storeDB(t)
	seedRow(t, owner, "credential_enc_key", plainSecret, nil)
	seedRow(t, owner, "two_factor_enc_key", plainSecret, nil)
	plantDataKey(t, pool)
	before := snapshot(t, owner)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	require.Error(t, err)
	assert.Equal(t, before, withoutKeyCheck(snapshot(t, owner)))
}

func TestGet_should_refuse_a_plain_data_key_row(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(),
		`INSERT INTO server_secrets (name, value) VALUES ($1, $2)
		 ON CONFLICT (name) DO UPDATE SET value = EXCLUDED.value, value_enc = NULL`,
		secretseal.DataKeySecretName, plantedKey)
	require.NoError(t, err)

	// Act
	_, err = s.Get(context.Background(), secretseal.DataKeySecretName)

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrPlainDataKey)
}

func TestOpenStore_should_start_with_a_new_data_key_after_the_plain_row_is_deleted(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	plantDataKey(t, pool)
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))
	require.Error(t, err)
	_, err = owner.Exec(context.Background(), `DELETE FROM server_secrets WHERE name = $1`, secretseal.DataKeySecretName)
	require.NoError(t, err)

	// Act
	s := openStore(t, pool, keyring(t, rootKeyA))
	key, err := secretseal.LoadDataKey(context.Background(), s)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []any{32, false}, []any{len(key), bytes.Equal(key, plantedKey)})
}

func TestOpenStore_should_keep_the_sealed_data_key_when_a_plain_value_is_written_beside_it(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	first, err := secretseal.LoadDataKey(context.Background(), openStore(t, pool, keyring(t, rootKeyA)))
	require.NoError(t, err)
	// The owner writes it: row level security refuses this UPDATE for
	// ggscale_app.
	_, err = owner.Exec(context.Background(), `UPDATE server_secrets SET value = $2 WHERE name = $1`, secretseal.DataKeySecretName, plantedKey)
	require.NoError(t, err)

	// Act
	second, err := secretseal.LoadDataKey(context.Background(), openStore(t, pool, keyring(t, rootKeyA)))

	// Assert
	require.NoError(t, err)
	row, _ := readRow(t, owner, secretseal.DataKeySecretName)
	assert.Equal(t, []any{first, []byte(nil)}, []any{second, row.Value})
}

func TestOpenStore_should_make_the_data_key_before_the_marker(t *testing.T) {
	// Arrange: the start stops at the insert of the marker.
	_, owner := storeDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopping := appPoolWithHook(t, &cancelHook{cancel: cancel, name: secretseal.ConversionMarkerName})

	// Act
	_, err := secretseal.OpenStore(ctx, stopping, keyring(t, rootKeyA))
	require.Error(t, err)

	// Assert
	_, dataKey := readRow(t, owner, secretseal.DataKeySecretName)
	_, marker := readRow(t, owner, secretseal.ConversionMarkerName)
	assert.Equal(t, []any{true, false}, []any{dataKey, marker})
}

func TestOpenStore_should_stop_when_the_data_key_row_is_missing_after_the_conversion(t *testing.T) {
	// Arrange: the row is lost, by a manual delete or a partial restore.
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `DELETE FROM server_secrets WHERE name = $1`, secretseal.DataKeySecretName)
	require.NoError(t, err)

	// Act
	_, err = secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorIs(t, err, secretseal.ErrDataKeyMissing)
}

func TestOpenStore_should_write_no_new_data_key_when_the_row_is_missing_after_the_conversion(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `DELETE FROM server_secrets WHERE name = $1`, secretseal.DataKeySecretName)
	require.NoError(t, err)

	// Act
	_, _ = secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	_, found := readRow(t, owner, secretseal.DataKeySecretName)
	assert.False(t, found)
}

func TestOpenStore_should_say_that_a_missing_data_key_row_comes_back_from_a_backup(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `DELETE FROM server_secrets WHERE name = $1`, secretseal.DataKeySecretName)
	require.NoError(t, err)

	// Act
	_, err = secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.ErrorContains(t, err, "row "+secretseal.DataKeySecretName+": restore the row from a backup")
}

func TestLoadDataKey_should_make_no_key_when_the_row_is_missing_after_the_conversion(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, keyring(t, rootKeyA))
	_, err := owner.Exec(context.Background(), `DELETE FROM server_secrets WHERE name = $1`, secretseal.DataKeySecretName)
	require.NoError(t, err)

	// Act
	_, err = secretseal.LoadDataKey(context.Background(), s)

	// Assert
	_, found := readRow(t, owner, secretseal.DataKeySecretName)
	assert.Equal(t, []any{true, false}, []any{errors.Is(err, secretseal.ErrDataKeyMissing), found})
}

// The crash points of a first start. Each case leaves the rows that a start
// that stopped at that point leaves, and the next start must end with one
// data key, the marker, and the key that the store had.
func TestOpenStore_should_recover_from_each_stop_of_a_first_start(t *testing.T) {
	cases := []struct {
		name string
		// drop are the rows that the stopped start did not write yet.
		drop []string
		// keepsKey is true when the data key of the stopped start stays.
		keepsKey bool
	}{
		{name: "after_the_key_check_row", drop: []string{secretseal.DataKeySecretName, secretseal.ConversionMarkerName}},
		{name: "after_the_data_key", drop: []string{secretseal.ConversionMarkerName}, keepsKey: true},
		{name: "after_the_marker", keepsKey: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Arrange
			pool, owner := storeDB(t)
			openStore(t, pool, keyring(t, rootKeyA))
			stopped, _ := readRow(t, owner, secretseal.DataKeySecretName)
			for _, name := range c.drop {
				_, err := owner.Exec(context.Background(), `DELETE FROM server_secrets WHERE name = $1`, name)
				require.NoError(t, err)
			}

			// Act
			s, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))
			require.NoError(t, err)
			key, err := secretseal.LoadDataKey(context.Background(), s)
			require.NoError(t, err)

			// Assert
			_, marker := readRow(t, owner, secretseal.ConversionMarkerName)
			sameKey := bytes.Equal(key, openRow(t, rootKeyA, stopped))
			assert.Equal(t, []any{true, c.keepsKey}, []any{marker, sameKey})
		})
	}
}

// pauseHook stops the insert of the data key row of one pool until release
// is closed.
type pauseHook struct {
	reached chan struct{}
	release chan struct{}
}

func (h *pauseHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "InsertSealedServerSecret") && len(data.Args) > 0 && data.Args[0] == secretseal.DataKeySecretName {
		close(h.reached)
		<-h.release
	}
	return ctx
}

func (h *pauseHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func appPoolWithHook(t *testing.T, hook pgx.QueryTracer) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(sharedStoreDSN(t))
	require.NoError(t, err)
	cfg.ConnConfig.Tracer = hook
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	return db.NewPool(app)
}

// cancelHook cancels the start when it inserts the row name: the start stops
// at that point, and the insert is not sent.
type cancelHook struct {
	cancel context.CancelFunc
	name   string
}

func (h *cancelHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "InsertSealedServerSecret") && len(data.Args) > 0 && data.Args[0] == h.name {
		h.cancel()
	}
	return ctx
}

func (h *cancelHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestOpenStore_should_write_no_marker_when_the_start_stops_at_the_data_key(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopping := appPoolWithHook(t, &cancelHook{cancel: cancel, name: secretseal.DataKeySecretName})

	// Act
	_, err := secretseal.OpenStore(ctx, stopping, keyring(t, rootKeyA))
	require.Error(t, err)
	_, marker := readRow(t, owner, secretseal.ConversionMarkerName)
	_, err = secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	assert.Equal(t, []any{false, nil}, []any{marker, err})
}

func TestOpenStore_should_give_two_hosts_that_start_together_one_data_key(t *testing.T) {
	// Arrange: host a finds no data key row and stops before its insert.
	// Host b then makes the row, and reads its key.
	pool, _ := storeDB(t)
	hook := &pauseHook{reached: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hook.release) }) }
	// A failed assert must not leave host a waiting.
	t.Cleanup(release)
	paused := appPoolWithHook(t, hook)
	type result struct {
		key []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := secretseal.OpenStore(context.Background(), paused, keyring(t, rootKeyA))
		if err != nil {
			done <- result{err: err}
			return
		}
		key, err := secretseal.LoadDataKey(context.Background(), s)
		done <- result{key: key, err: err}
	}()
	select {
	case <-hook.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("host a did not reach the insert of the data key row")
	}
	storeB, errB := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))
	var keyB []byte
	if errB == nil {
		keyB, errB = secretseal.LoadDataKey(context.Background(), storeB)
	}

	// Act
	release()
	a := <-done

	// Assert
	require.NoError(t, errB)
	require.NoError(t, a.err)
	assert.Equal(t, keyB, a.key)
}
