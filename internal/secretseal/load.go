package secretseal

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"

	"github.com/automoto/gg-scale/internal/db"
)

// keySecretName is the server_secrets row holding the auto-generated
// credential encryption key.
const keySecretName = "credential_enc_key" //nolint:gosec // row name in server_secrets, not credential material

// Load resolves the credential-sealing key at boot, mirroring twofactor.Load.
// With CREDENTIAL_ENC_KEY set, that key is primary; a previously
// auto-generated database key is kept as a decrypt-only fallback. With no env
// key, the database key is used — generated and persisted on first boot, so
// sealing works with zero configuration. Generation is race-safe across
// instances (INSERT ... ON CONFLICT DO NOTHING, then read back the winner).
func Load(ctx context.Context, pool *db.Pool, envHexKey string) (*Cipher, error) {
	var envKey []byte
	if envHexKey != "" {
		k, err := decodeHexKey(envHexKey)
		if err != nil {
			return nil, err
		}
		envKey = k
	}
	dbKey, err := pool.ServerSecret(ctx, keySecretName)
	if err != nil {
		return nil, fmt.Errorf("secretseal key: %w", err)
	}

	switch {
	case envKey != nil && dbKey == nil:
		// Operator opted for env-only key storage; never create a DB key.
		return NewCipherKeyring(envKey)
	case envKey != nil:
		slog.Info("secretseal: CREDENTIAL_ENC_KEY active; database key kept for decrypting older values")
		return NewCipherKeyring(envKey, dbKey)
	case dbKey != nil:
		slog.Info("secretseal: using the database-stored key; set CREDENTIAL_ENC_KEY to keep it out of DB backups")
		return NewCipherKeyring(dbKey)
	}

	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("secretseal key: %w", err)
	}
	dbKey, err = pool.EnsureServerSecret(ctx, keySecretName, fresh)
	if err != nil {
		return nil, fmt.Errorf("secretseal key: %w", err)
	}
	slog.Info("secretseal: generated a key into the database; set CREDENTIAL_ENC_KEY to keep it out of DB backups")
	return NewCipherKeyring(dbKey)
}
