//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/verifycode"
)

var rootKeyC = bytes.Repeat([]byte{0x33}, 32)

// loaded is the value of each loader that reads a key from server_secrets.
type loaded struct {
	jwt, csrf, verify, data []byte
}

// loadAll runs the loaders of a start against s. The first start generates
// each key; a later start reads it.
func loadAll(t *testing.T, s *secretseal.Store) loaded {
	t.Helper()
	ctx := context.Background()
	_, err := auth.Load(ctx, s, "")
	require.NoError(t, err)
	jwt, err := s.Get(ctx, "jwt_signing_key")
	require.NoError(t, err)
	csrf, err := controlpanel.LoadCSRFKey(ctx, s)
	require.NoError(t, err)
	verify, err := verifycode.LoadSigningKey(ctx, s, "")
	require.NoError(t, err)
	data, err := secretseal.LoadDataKey(ctx, s)
	require.NoError(t, err)
	return loaded{jwt: jwt, csrf: csrf, verify: verify, data: data}
}

// rowsUnder reports for each row whether key alone opens its sealed copy and
// the plain value is NULL.
func rowsUnder(t *testing.T, owner *pgxpool.Pool, key []byte) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	for _, r := range snapshot(t, owner) {
		_, err := keyring(t, key).DecryptWithAD(r.ValueEnc, secretseal.ServerSecretAD(r.Name))
		got[r.Name] = err == nil && r.Value == nil
	}
	return got
}

func allTrue(m map[string]bool) bool {
	for _, ok := range m {
		if !ok {
			return false
		}
	}
	return len(m) > 0
}

// captureLog sends the default logger to a buffer until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var mu sync.Mutex
	buf := &bytes.Buffer{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(lockedWriter{mu: &mu, w: buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return buf
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// logRecord returns the first record whose message holds text.
func logRecord(t *testing.T, buf *bytes.Buffer, text string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		if msg, _ := m["msg"].(string); strings.Contains(msg, text) {
			return m
		}
	}
	return nil
}

// waitForLockWaits waits until n sessions wait for a lock.
func waitForLockWaits(t *testing.T, owner *pgxpool.Pool, n int) {
	t.Helper()
	for range 500 {
		var waiting int
		require.NoError(t, owner.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'`).Scan(&waiting))
		if waiting >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fewer than %d sessions wait for a lock", n)
}

// sealedUnderA is a store whose rows were made by starts with root key A.
func sealedUnderA(t *testing.T) (*db.Pool, *pgxpool.Pool, loaded) {
	t.Helper()
	pool, owner := storeDB(t)
	before := loadAll(t, openStore(t, pool, keyring(t, rootKeyA)))
	return pool, owner, before
}

func TestOpenStore_should_seal_each_row_again_under_the_new_key_at_a_rotation(t *testing.T) {
	// Arrange
	pool, owner, before := sealedUnderA(t)
	logs := captureLog(t)

	// Act: deploy 1 (new key and previous key), then deploy 2 (new key only).
	openStore(t, pool, keyring(t, rootKeyB, rootKeyA))
	afterRotation := rowsUnder(t, owner, rootKeyB)
	after := loadAll(t, openStore(t, pool, keyring(t, rootKeyB)))

	// Assert
	record := logRecord(t, logs, "sealed again")
	require.NotNil(t, record)
	assert.Equal(t,
		[]any{true, before, float64(len(afterRotation))},
		[]any{allTrue(afterRotation), after, record["count"]})
}

func TestOpenStore_should_stop_and_write_nothing_with_only_the_old_key_after_a_rotation(t *testing.T) {
	// Arrange
	pool, owner, _ := sealedUnderA(t)
	openStore(t, pool, keyring(t, rootKeyB, rootKeyA))
	stored := snapshot(t, owner)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyA))

	// Assert
	require.ErrorIs(t, err, secretseal.ErrWrongRootKey)
	assert.Equal(t, stored, snapshot(t, owner))
}

func TestOpenStore_should_rotate_once_when_two_hosts_with_the_same_new_key_start_together(t *testing.T) {
	// Arrange
	pool, owner, before := sealedUnderA(t)
	errs := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyB, rootKeyA))
			errs <- err
		}()
	}

	// Act
	close(start)
	first, second := <-errs, <-errs

	// Assert
	require.NoError(t, first)
	require.NoError(t, second)
	after := loadAll(t, openStore(t, pool, keyring(t, rootKeyB)))
	assert.Equal(t, []any{true, before}, []any{allTrue(rowsUnder(t, owner, rootKeyB)), after})
}

// Two hosts hold the same previous key and a different new key (an operator
// mistake). Both read the key check row under the old key before either
// writes. The first write wins; the second host's compare changes no row, it
// reads the row again, cannot open it, and stops before any other write.
func TestOpenStore_should_stop_the_second_host_when_hosts_rotate_to_different_keys(t *testing.T) {
	// Arrange: a transaction holds the key check row, so both writes wait.
	pool, owner, _ := sealedUnderA(t)
	ctx := context.Background()
	holder, err := owner.Begin(ctx)
	require.NoError(t, err)
	// Runs before the pools close, so a failed wait does not hang the test.
	t.Cleanup(func() { _ = holder.Rollback(ctx) })
	_, err = holder.Exec(ctx, `SELECT 1 FROM server_secrets WHERE name = $1 FOR UPDATE`, secretseal.KeyCheckSecretName)
	require.NoError(t, err)
	errB := make(chan error, 1)
	errA := make(chan error, 1)
	go func() {
		_, err := secretseal.OpenStore(ctx, pool, keyring(t, rootKeyB, rootKeyA))
		errA <- err
	}()
	waitForLockWaits(t, owner, 1)
	go func() {
		_, err := secretseal.OpenStore(ctx, pool, keyring(t, rootKeyC, rootKeyA))
		errB <- err
	}()
	waitForLockWaits(t, owner, 2)

	// Act
	require.NoError(t, holder.Commit(ctx))
	gotA, gotB := <-errA, <-errB

	// Assert
	require.NoError(t, gotA)
	underC := rowsUnder(t, owner, rootKeyC)
	anyUnderC := false
	for _, ok := range underC {
		anyUnderC = anyUnderC || ok
	}
	assert.Equal(t,
		[]any{true, true, false},
		[]any{errorIsWrongRootKey(gotB), allTrue(rowsUnder(t, owner, rootKeyB)), anyUnderC})
}

func errorIsWrongRootKey(err error) bool {
	return err != nil && strings.Contains(err.Error(), secretseal.ErrWrongRootKey.Error())
}

func TestOpenStore_should_finish_a_rotation_that_stopped_in_the_middle(t *testing.T) {
	// Arrange: the key check row and one more row are under the new key, the
	// other rows are still under the old key.
	pool, owner, before := sealedUnderA(t)
	for _, name := range []string{secretseal.KeyCheckSecretName, "jwt_signing_key"} {
		row, found := readRow(t, owner, name)
		require.True(t, found)
		_, err := owner.Exec(context.Background(), `UPDATE server_secrets SET value_enc = $2 WHERE name = $1`,
			name, seal(t, rootKeyB, name, openRow(t, rootKeyA, row)))
		require.NoError(t, err)
	}

	// Act
	openStore(t, pool, keyring(t, rootKeyB, rootKeyA))

	// Assert
	after := loadAll(t, openStore(t, pool, keyring(t, rootKeyB)))
	assert.Equal(t, []any{true, before}, []any{allTrue(rowsUnder(t, owner, rootKeyB)), after})
}

func TestOpenStore_should_say_that_the_previous_key_can_be_removed_when_no_row_needs_it(t *testing.T) {
	// Arrange
	pool, _, _ := sealedUnderA(t)
	openStore(t, pool, keyring(t, rootKeyB, rootKeyA))
	logs := captureLog(t)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyB, rootKeyA))

	// Assert
	require.NoError(t, err)
	assert.NotNil(t, logRecord(t, logs, "SERVER_ENC_KEY_PREVIOUS opens no row"))
}
