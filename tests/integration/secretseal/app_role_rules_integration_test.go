//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// chosenKey is a key that a writer with the rights of ggscale_app chose.
var chosenKey = bytes.Repeat([]byte{0x5a}, 32)

// tryAsApp runs one statement with the rights of ggscale_app only and
// returns its error.
func tryAsApp(pool *db.Pool, sql string, args ...any) error {
	ctx := context.Background()
	return pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
}

// isRowSecurityRefusal is true for the error of a row that a row level
// security policy refuses.
func isRowSecurityRefusal(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501" &&
		pgErr.Message == `new row violates row-level security policy for table "server_secrets"`
}

// The server never writes a plain value in an UPDATE, and never clears both
// copies. Each statement here is one that only a writer outside the server
// sends.
func TestServerSecrets_should_refuse_an_app_role_update_that_the_server_never_sends(t *testing.T) {
	cases := []struct {
		name    string
		rootKey bool
		sql     string
		args    []any
	}{
		{"a_chosen_plain_jwt_key_with_no_root_key", false,
			`UPDATE server_secrets SET value = $2 WHERE name = $1`, []any{"jwt_signing_key", chosenKey}},
		{"a_plain_data_key_over_the_sealed_one", true,
			`UPDATE server_secrets SET value = $2, value_enc = NULL WHERE name = $1`, []any{secretseal.DataKeySecretName, chosenKey}},
		{"a_clear_of_the_only_copy_with_no_root_key", false,
			`UPDATE server_secrets SET value = NULL WHERE name = $1`, []any{"jwt_signing_key"}},
		{"a_clear_of_the_sealed_copy", true,
			`UPDATE server_secrets SET value_enc = NULL WHERE name = $1`, []any{"jwt_signing_key"}},
		{"an_insert_that_updates_the_plain_jwt_key_on_conflict", false,
			`INSERT INTO server_secrets (name, value) VALUES ($1, $2) ON CONFLICT (name) DO UPDATE SET value = EXCLUDED.value`,
			[]any{"jwt_signing_key", chosenKey}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Arrange
			ctx := context.Background()
			pool, _ := storeDB(t)
			s := plainStore(t, pool)
			if c.rootKey {
				s = openStore(t, pool, keyring(t, rootKeyA))
				_, err := secretseal.LoadDataKey(ctx, s)
				require.NoError(t, err)
			}
			_, err := auth.Load(ctx, s, "")
			require.NoError(t, err)

			// Act
			err = tryAsApp(pool, c.sql, c.args...)

			// Assert
			assert.True(t, isRowSecurityRefusal(err), "got %v", err)
		})
	}
}

func TestAuthLoad_should_not_sign_with_a_key_that_the_app_role_wrote_with_no_root_key(t *testing.T) {
	// Arrange: a start with no root key made the JWT signing key. A writer
	// with the rights of ggscale_app tries to replace it. The policy binds
	// that role; a login that can leave it (RESET ROLE) is not bound.
	ctx := context.Background()
	pool, _ := storeDB(t)
	var user string
	require.NoError(t, pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT current_user`).Scan(&user)
	}))
	_, err := auth.Load(ctx, plainStore(t, pool), "")
	require.NoError(t, err)
	_ = tryAsApp(pool, `UPDATE server_secrets SET value = $2 WHERE name = $1`, "jwt_signing_key", chosenKey)
	writer, err := auth.NewSigner(chosenKey)
	require.NoError(t, err)
	forged, err := writer.Sign(auth.Claims{PlayerID: 1, TenantID: 1, ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)

	// Act
	server, err := auth.Load(ctx, plainStore(t, pool), "")
	require.NoError(t, err)
	_, verifyErr := server.Verify(forged)

	// Assert: the writes ran as ggscale_app, and the forged token fails.
	assert.Equal(t, []any{"ggscale_app", true}, []any{user, verifyErr != nil})
}
