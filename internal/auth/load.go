package auth

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"

	"github.com/automoto/gg-scale/internal/db"
)

// keySecretName is the server_secrets row holding the auto-generated JWT
// signing key.
const keySecretName = "jwt_signing_key" //nolint:gosec // row name in server_secrets, not credential material

// Load resolves the JWT signing key at boot. With JWT_SIGNING_KEY set, that
// key is used and the database is never touched. With no env key, the
// database key is used — generated and persisted on first boot, so player
// sessions survive restarts with zero configuration. Generation is race-safe
// across instances (INSERT ... ON CONFLICT DO NOTHING, then read back the
// winner). Unlike the two-factor key there is no keyring: switching to an
// env key invalidates in-flight access tokens, and clients recover through
// the refresh flow within the token TTL.
func Load(ctx context.Context, pool *db.Pool, envHex string) (*Signer, error) {
	if envHex != "" {
		return NewSignerFromHex(envHex)
	}

	dbKey, err := pool.ServerSecret(ctx, keySecretName)
	if err != nil {
		return nil, fmt.Errorf("auth: signing key: %w", err)
	}
	if dbKey != nil {
		slog.Info("auth: using the database-stored JWT signing key; set JWT_SIGNING_KEY to keep it out of DB backups")
		return NewSigner(dbKey)
	}

	fresh := make([]byte, minKeyLen)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("auth: signing key: %w", err)
	}
	dbKey, err = pool.EnsureServerSecret(ctx, keySecretName, fresh)
	if err != nil {
		return nil, fmt.Errorf("auth: signing key: %w", err)
	}
	slog.Info("auth: generated a JWT signing key into the database; set JWT_SIGNING_KEY to keep it out of DB backups")
	return NewSigner(dbKey)
}
