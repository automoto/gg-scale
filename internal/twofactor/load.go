package twofactor

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"

	"github.com/automoto/gg-scale/internal/secretseal"
)

// keySecretName is the server_secrets row holding the auto-generated
// two-factor encryption key.
const keySecretName = "two_factor_enc_key" //nolint:gosec // row name in server_secrets, not credential material

// Load resolves the two-factor key material at boot. With TWO_FACTOR_ENC_KEY
// set, that key is primary; a previously auto-generated database key is kept
// as a decrypt-only fallback so older enrollments survive the switch. With no
// env key, the database key is used — generated and persisted on first boot,
// so 2FA works with zero configuration. Generation is race-safe across
// instances (INSERT ... ON CONFLICT DO NOTHING, then read back the winner).
func Load(ctx context.Context, secrets *secretseal.Store, envHexKey string) (*Cipher, error) {
	legacy, err := LoadLegacy(ctx, secrets, envHexKey)
	if err != nil || legacy != nil {
		return legacy, err
	}
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("two-factor key: %w", err)
	}
	dbKey, err := secrets.Ensure(ctx, keySecretName, fresh)
	if err != nil {
		return nil, fmt.Errorf("two-factor key: %w", err)
	}
	slog.Info("two-factor: generated a key into the database", "storage", secrets.StorageNote())
	return NewCipherKeyring(dbKey)
}

// LoadLegacy returns the keyring of the keys that Load uses, in the same
// order (TWO_FACTOR_ENC_KEY first, then the database key), or nil when there
// is neither. It never generates a key. With a root key the keyring only
// opens secrets for the conversion to the data key.
func LoadLegacy(ctx context.Context, secrets *secretseal.Store, envHexKey string) (*Cipher, error) {
	var envKey []byte
	if envHexKey != "" {
		k, err := decodeHexKey(envHexKey)
		if err != nil {
			return nil, err
		}
		envKey = k
	}
	dbKey, err := secrets.Get(ctx, keySecretName)
	if err != nil {
		return nil, fmt.Errorf("two-factor key: %w", err)
	}

	if secrets.Sealed() && (envKey != nil || dbKey != nil) {
		// With a root key the data key seals each secret; these keys only
		// open secrets for the conversion to it.
		slog.Info("two-factor: legacy keys only open secrets for the conversion to the data key",
			"env_key", envKey != nil, "database_key", dbKey != nil)
	}
	switch {
	case envKey != nil && dbKey == nil:
		// Operator opted for env-only key storage; never create a DB key.
		return NewCipherKeyring(envKey)
	case envKey != nil:
		if !secrets.Sealed() {
			slog.Info("two-factor: TWO_FACTOR_ENC_KEY active; database key kept for decrypting older enrollments")
		}
		return NewCipherKeyring(envKey, dbKey)
	case dbKey != nil:
		if !secrets.Sealed() {
			slog.Info("two-factor: using the database-stored key", "storage", secrets.StorageNote())
		}
		return NewCipherKeyring(dbKey)
	}
	return nil, nil
}
