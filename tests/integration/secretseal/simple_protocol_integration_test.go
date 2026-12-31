//go:build integration

package secretseal_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// simpleAppPool opens a pool that runs as ggscale_app with the simple
// protocol, as default_query_exec_mode=simple_protocol in DATABASE_URL does.
func simpleAppPool(t *testing.T) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(sharedStoreDSN(t))
	require.NoError(t, err)
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	return db.NewPool(app)
}

// Each write of the store with the simple protocol: the insert of the key
// check row, the marker and the data key (InsertSealedServerSecret), the seal
// of a plain row (SealServerSecret), the clear of a plain value beside a
// sealed copy (ClearServerSecretValue), and a rotation (ResealServerSecret).
func TestOpenStore_should_write_each_row_with_the_simple_protocol(t *testing.T) {
	// Arrange
	_, owner := storeDB(t)
	pool := simpleAppPool(t)
	seedRow(t, owner, "plain_row", plainSecret, nil)
	seedRow(t, owner, "both_row", plainSecret, seal(t, rootKeyA, "both_row", plainSecret))

	// Act
	openStore(t, pool, keyring(t, rootKeyA))
	s, err := secretseal.OpenStore(context.Background(), pool, keyring(t, rootKeyB, rootKeyA))
	require.NoError(t, err)
	_, err = secretseal.LoadDataKey(context.Background(), s)
	require.NoError(t, err)

	// Assert: each row opens under the new key and has no plain value.
	opened := map[string]string{}
	for _, r := range snapshot(t, owner) {
		require.Nil(t, r.Value, r.Name)
		opened[r.Name] = string(openRow(t, rootKeyB, r))
	}
	assert.Equal(t, []string{string(plainSecret), string(plainSecret)}, []string{opened["plain_row"], opened["both_row"]})
}
