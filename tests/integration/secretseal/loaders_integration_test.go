//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/billing"
	"github.com/automoto/gg-scale/internal/entitlement"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// loader runs one server_secrets loader with no env value, so that it uses
// the database row.
type loader struct {
	row  string
	load func(ctx context.Context, s *secretseal.Store) error
}

var loaders = []loader{
	{row: "jwt_signing_key", load: func(ctx context.Context, s *secretseal.Store) error {
		_, err := auth.Load(ctx, s, "")
		return err
	}},
	{row: "email_verify_signing_key_v1", load: func(ctx context.Context, s *secretseal.Store) error {
		_, err := verifycode.LoadSigningKey(ctx, s, "")
		return err
	}},
	{row: "two_factor_enc_key", load: func(ctx context.Context, s *secretseal.Store) error {
		_, err := twofactor.Load(ctx, s, "")
		return err
	}},
	{row: "credential_enc_key", load: func(ctx context.Context, s *secretseal.Store) error {
		_, err := secretseal.Load(ctx, s, "")
		return err
	}},
	{row: "billing_handoff_key", load: func(ctx context.Context, s *secretseal.Store) error {
		_, err := billing.LoadHandoffKey(ctx, s, "")
		return err
	}},
	{row: "entitlement_api_token", load: func(ctx context.Context, s *secretseal.Store) error {
		_, err := entitlement.LoadToken(ctx, s, "")
		return err
	}},
}

func TestLoaders_should_refuse_a_row_with_no_value(t *testing.T) {
	values := map[string][]byte{"null_value": nil, "empty_value": {}}
	roots := map[string][]byte{"with_a_root_key": rootKeyA, "without_a_root_key": nil}
	for _, l := range loaders {
		for valueName, value := range values {
			for rootName, rootKey := range roots {
				t.Run(l.row+"/"+valueName+"/"+rootName, func(t *testing.T) {
					// Arrange
					pool, owner := storeDB(t)
					var root *secretseal.Cipher
					if rootKey != nil {
						root = keyring(t, rootKey)
					}
					s := openStore(t, pool, root)
					seedRow(t, owner, l.row, value, nil)
					before := snapshot(t, owner)

					// Act
					err := l.load(context.Background(), s)

					// Assert
					assert.ErrorIs(t, err, secretseal.ErrNoValue)
					assert.Equal(t, before, snapshot(t, owner))
				})
			}
		}
	}
}

func TestLoaders_should_store_a_generated_secret_sealed_with_a_null_value(t *testing.T) {
	for _, l := range loaders {
		t.Run(l.row, func(t *testing.T) {
			// Arrange
			pool, owner := storeDB(t)
			s := openStore(t, pool, keyring(t, rootKeyA))

			// Act
			require.NoError(t, l.load(context.Background(), s))

			// Assert
			row, found := readRow(t, owner, l.row)
			require.True(t, found)
			assert.Equal(t, []any{[]byte(nil), true}, []any{row.Value, len(openRow(t, rootKeyA, row)) > 0})
		})
	}
}

func TestLoaders_should_refuse_a_row_that_no_root_key_opens(t *testing.T) {
	for _, l := range loaders {
		t.Run(l.row, func(t *testing.T) {
			// Arrange
			pool, owner := storeDB(t)
			s := openStore(t, pool, keyring(t, rootKeyA))
			seedRow(t, owner, l.row, nil, seal(t, rootKeyB, l.row, plainSecret))
			before := snapshot(t, owner)

			// Act
			err := l.load(context.Background(), s)

			// Assert
			assert.ErrorIs(t, err, secretseal.ErrCannotOpen)
			assert.Equal(t, before, snapshot(t, owner))
		})
	}
}

func TestLoaders_should_keep_using_a_plain_key_after_it_is_sealed(t *testing.T) {
	for _, l := range loaders {
		t.Run(l.row, func(t *testing.T) {
			// Arrange
			pool, owner := storeDB(t)
			value := plainSecret
			if l.row == "entitlement_api_token" {
				value = []byte(strings.Repeat("ab", 32))
			}
			seedRow(t, owner, l.row, value, nil)
			s := openStore(t, pool, keyring(t, rootKeyA))

			// Act
			err := l.load(context.Background(), s)

			// Assert
			require.NoError(t, err)
			row, _ := readRow(t, owner, l.row)
			assert.Equal(t, value, openRow(t, rootKeyA, row))
		})
	}
}

func TestOpenStore_should_seal_a_row_that_no_loader_reads(t *testing.T) {
	// Arrange: JWT_SIGNING_KEY is set, so auth.Load does not read the row
	// that an earlier start without the env key stored.
	pool, owner := storeDB(t)
	seedRow(t, owner, "jwt_signing_key", plainSecret, nil)

	// Act
	s := openStore(t, pool, keyring(t, rootKeyA))
	_, err := auth.Load(context.Background(), s, strings.Repeat("ab", 32))

	// Assert
	require.NoError(t, err)
	row, _ := readRow(t, owner, "jwt_signing_key")
	assert.Equal(t, []any{[]byte(nil), plainSecret}, []any{row.Value, openRow(t, rootKeyA, row)})
}

func TestLoadHandoffKey_should_refuse_a_stored_key_that_is_not_32_bytes(t *testing.T) {
	// Arrange
	pool, owner := storeDB(t)
	s := openStore(t, pool, nil)
	seedRow(t, owner, "billing_handoff_key", bytes.Repeat([]byte{0x01}, 16), nil)

	// Act
	_, err := billing.LoadHandoffKey(context.Background(), s, "")

	// Assert
	assert.ErrorContains(t, err, "billing handoff key: stored key has 16 bytes, want 32")
}
