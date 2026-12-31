//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// One database serves the store tests. Each test empties server_secrets
// first, so the tests do not run in parallel.
var (
	sharedOnce sync.Once
	sharedCtr  testcontainers.Container
	sharedDSN  string
	sharedErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedCtr != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = sharedCtr.Terminate(ctx)
		cancel()
	}
	os.Exit(code)
}

func sharedStoreDSN(t *testing.T) string {
	t.Helper()
	sharedOnce.Do(func() {
		ctx := context.Background()
		ctr, err := tcpostgres.Run(ctx,
			"postgres:17",
			tcpostgres.WithDatabase("ggscale_test"),
			tcpostgres.WithUsername("ggscale"),
			tcpostgres.WithPassword("ggscale"),
			tcpostgres.BasicWaitStrategies(),
		)
		if err != nil {
			sharedErr = err
			return
		}
		sharedCtr = ctr
		dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			sharedErr = err
			return
		}
		dir, err := filepath.Abs(filepath.Join("..", "..", "..", "db", "migrations"))
		if err != nil {
			sharedErr = err
			return
		}
		r, err := migrate.New(dsn, dir)
		if err != nil {
			sharedErr = err
			return
		}
		sharedErr = r.Up()
		_ = r.Close()
		sharedDSN = dsn
	})
	require.NoError(t, sharedErr)
	return sharedDSN
}

// storeDB returns a pool that runs as ggscale_app, as the server does, and an
// owner pool for the arrange and assert steps. server_secrets starts empty.
func storeDB(t *testing.T) (*db.Pool, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	dsn := sharedStoreDSN(t)

	owner, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(owner.Close)
	_, err = owner.Exec(ctx, `DELETE FROM server_secrets`)
	require.NoError(t, err)

	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	app, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	return db.NewPool(app), owner
}

type secretRow struct {
	Name     string
	Value    []byte
	ValueEnc []byte
}

func snapshot(t *testing.T, owner *pgxpool.Pool) []secretRow {
	t.Helper()
	rows, err := owner.Query(context.Background(),
		`SELECT name, value, value_enc FROM server_secrets ORDER BY name`)
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (secretRow, error) {
		var s secretRow
		err := r.Scan(&s.Name, &s.Value, &s.ValueEnc)
		return s, err
	})
	require.NoError(t, err)
	return got
}

func readRow(t *testing.T, owner *pgxpool.Pool, name string) (secretRow, bool) {
	t.Helper()
	for _, r := range snapshot(t, owner) {
		if r.Name == name {
			return r, true
		}
	}
	return secretRow{}, false
}

func seedRow(t *testing.T, owner *pgxpool.Pool, name string, value, valueEnc []byte) {
	t.Helper()
	_, err := owner.Exec(context.Background(),
		`INSERT INTO server_secrets (name, value, value_enc) VALUES ($1, $2, $3)`, name, value, valueEnc)
	require.NoError(t, err)
}

var (
	rootKeyA = bytes.Repeat([]byte{0x11}, 32)
	rootKeyB = bytes.Repeat([]byte{0x22}, 32)
)

func keyring(t *testing.T, keys ...[]byte) *secretseal.Cipher {
	t.Helper()
	c, err := secretseal.NewCipherKeyring(keys...)
	require.NoError(t, err)
	return c
}

// seal seals plain as the store seals the row name: under key, with the row
// name as associated data.
func seal(t *testing.T, key []byte, name string, plain []byte) []byte {
	t.Helper()
	sealed, err := keyring(t, key).EncryptWithAD(plain, secretseal.ServerSecretAD(name))
	require.NoError(t, err)
	return sealed
}

// openRow opens the sealed copy of a row as the store does.
func openRow(t *testing.T, key []byte, row secretRow) []byte {
	t.Helper()
	plain, err := keyring(t, key).DecryptWithAD(row.ValueEnc, secretseal.ServerSecretAD(row.Name))
	require.NoError(t, err)
	return plain
}

func openStore(t *testing.T, pool *db.Pool, root *secretseal.Cipher) *secretseal.Store {
	t.Helper()
	s, err := secretseal.OpenStore(context.Background(), pool, root)
	require.NoError(t, err)
	return s
}

func plainStore(t *testing.T, pool *db.Pool) *secretseal.Store {
	t.Helper()
	return openStore(t, pool, nil)
}
