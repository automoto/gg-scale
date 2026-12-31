//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

func anyTrue(m map[string]bool) bool {
	for _, ok := range m {
		if ok {
			return true
		}
	}
	return false
}

// raceToReseal starts the winner, then the loser, while a transaction holds
// the key check row. Both read the row under the old key before either
// writes. The winner waits first, so its write runs first; the loser's
// compare changes no row, it reads the row again, cannot open it, and stops
// before any other write.
func raceToReseal(t *testing.T, pool *db.Pool, owner *pgxpool.Pool, winner, loser *secretseal.Cipher) (error, error) {
	t.Helper()
	ctx := context.Background()
	holder, err := owner.Begin(ctx)
	require.NoError(t, err)
	// Runs before the pools close, so a failed wait does not hang the test.
	t.Cleanup(func() { _ = holder.Rollback(ctx) })
	_, err = holder.Exec(ctx, `SELECT 1 FROM server_secrets WHERE name = $1 FOR UPDATE`, secretseal.KeyCheckSecretName)
	require.NoError(t, err)
	errWinner := make(chan error, 1)
	errLoser := make(chan error, 1)
	go func() {
		_, err := secretseal.OpenStore(ctx, pool, winner)
		errWinner <- err
	}()
	waitForLockWaits(t, owner, 1)
	go func() {
		_, err := secretseal.OpenStore(ctx, pool, loser)
		errLoser <- err
	}()
	waitForLockWaits(t, owner, 2)
	require.NoError(t, holder.Commit(ctx))
	return <-errWinner, <-errLoser
}

// loserAfterWinner starts the loser after the winner's start committed. The
// loser stops at the key check row and writes nothing.
func loserAfterWinner(t *testing.T, pool *db.Pool, owner *pgxpool.Pool, winner, loser *secretseal.Cipher) (error, error) {
	t.Helper()
	ctx := context.Background()
	_, errWinner := secretseal.OpenStore(ctx, pool, winner)
	stored := snapshot(t, owner)
	_, errLoser := secretseal.OpenStore(ctx, pool, loser)
	require.Equal(t, stored, snapshot(t, owner), "the host that lost wrote a row")
	return errWinner, errLoser
}

// winnerStopsAfterKeyCheck seals only the key check row under the winner's
// key, as a winner that stopped after that write leaves it. The loser starts
// later, stops, and writes nothing. The winner's next start finishes.
func winnerStopsAfterKeyCheck(t *testing.T, pool *db.Pool, owner *pgxpool.Pool, winner, loser *secretseal.Cipher) (error, error) {
	t.Helper()
	ctx := context.Background()
	row, found := readRow(t, owner, secretseal.KeyCheckSecretName)
	require.True(t, found)
	resealed, err := winner.EncryptWithAD(openRow(t, rootKeyA, row), secretseal.ServerSecretAD(row.Name))
	require.NoError(t, err)
	_, err = owner.Exec(ctx, `UPDATE server_secrets SET value_enc = $2 WHERE name = $1`, row.Name, resealed)
	require.NoError(t, err)
	stored := snapshot(t, owner)
	_, errLoser := secretseal.OpenStore(ctx, pool, loser)
	require.Equal(t, stored, snapshot(t, owner), "the host that lost wrote a row")
	_, errWinner := secretseal.OpenStore(ctx, pool, winner)
	return errWinner, errLoser
}

// Two hosts hold the same previous key and a different new key (an operator
// mistake). In each order, one host stops at the key check row, and the store
// opens with the key of the other host.
func TestOpenStore_should_stop_the_host_that_loses_when_hosts_rotate_to_different_keys(t *testing.T) {
	hostA, hostB := rootKeyB, rootKeyC
	tests := []struct {
		name          string
		winner, loser []byte
		run           func(*testing.T, *db.Pool, *pgxpool.Pool, *secretseal.Cipher, *secretseal.Cipher) (error, error)
	}{
		{"host A wins the race", hostA, hostB, raceToReseal},
		{"host B wins the race", hostB, hostA, raceToReseal},
		{"the loser reads after the winner committed", hostA, hostB, loserAfterWinner},
		{"the winner stops after the key check row", hostB, hostA, winnerStopsAfterKeyCheck},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			pool, owner, before := sealedUnderA(t)

			// Act
			errWinner, errLoser := tt.run(t, pool, owner,
				keyring(t, tt.winner, rootKeyA), keyring(t, tt.loser, rootKeyA))

			// Assert
			require.NoError(t, errWinner)
			assert.Equal(t,
				[]any{true, true, false, before},
				[]any{
					errorIsWrongRootKey(errLoser),
					allTrue(rowsUnder(t, owner, tt.winner)),
					anyTrue(rowsUnder(t, owner, tt.loser)),
					loadAll(t, openStore(t, pool, keyring(t, tt.winner))),
				})
		})
	}
}

// The previous key opens a frame only with the row name that it was sealed
// for, as the new key does. A copy in another row stops the start, and the
// start does not seal that copy again.
func TestOpenStore_should_stop_on_a_frame_of_another_row_under_the_previous_key_at_a_rotation(t *testing.T) {
	// Arrange
	pool, owner, _ := sealedUnderA(t)
	jwt, found := readRow(t, owner, "jwt_signing_key")
	require.True(t, found)
	const copied = "copied_row"
	seedRow(t, owner, copied, nil, jwt.ValueEnc)

	// Act
	_, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyB, rootKeyA))

	// Assert
	require.Error(t, err)
	row, _ := readRow(t, owner, copied)
	assert.Equal(t,
		[]any{true, true, jwt.ValueEnc},
		[]any{errors.Is(err, secretseal.ErrCannotOpen), strings.Contains(err.Error(), "row "+copied+":"), row.ValueEnc})
}

// Crossed keys: host A has new key A and previous key B, host B has new key B
// and previous key A (an operator mistake). Each start opens both keys and
// seals each row under its own new key. No row is lost while both keys stay,
// but the rows can end mixed, and the line that says the previous key opens
// no row can be wrong at once.
func TestOpenStore_should_keep_rows_open_but_mixed_when_hosts_rotate_with_crossed_keys(t *testing.T) {
	// Arrange
	pool, owner, before := sealedUnderA(t)
	ctx := context.Background()
	logs := captureLog(t)
	storeB := openStore(t, pool, keyring(t, rootKeyB, rootKeyA))
	bSaidRemovable := logRecord(t, logs, "SERVER_ENC_KEY_PREVIOUS opens no row") != nil

	// Act: host A starts after host B, then host B writes a new row.
	storeA := openStore(t, pool, keyring(t, rootKeyA, rootKeyB))
	_, errBAlone := secretseal.OpenStore(ctx, pool, keyring(t, rootKeyB))
	const added = "added_row"
	_, err := storeB.Ensure(ctx, added, []byte("a value of host B"))
	require.NoError(t, err)

	// Assert
	underA, underB := rowsUnder(t, owner, rootKeyA), rowsUnder(t, owner, rootKeyB)
	assert.Equal(t,
		[]any{true, true, true, true, before, before},
		[]any{
			bSaidRemovable,
			errors.Is(errBAlone, secretseal.ErrWrongRootKey),
			underA["jwt_signing_key"],
			underB[added],
			loadAll(t, storeA),
			loadAll(t, storeB),
		})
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
