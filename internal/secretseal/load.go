package secretseal

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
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
func Load(ctx context.Context, secrets *Store, envHexKey string) (*Cipher, error) {
	legacy, err := LoadLegacy(ctx, secrets, envHexKey)
	if err != nil || legacy != nil {
		return legacy, err
	}
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("secretseal key: %w", err)
	}
	dbKey, err := secrets.Ensure(ctx, keySecretName, fresh)
	if err != nil {
		return nil, fmt.Errorf("secretseal key: %w", err)
	}
	slog.Info("secretseal: generated a key into the database", "storage", secrets.StorageNote())
	return NewCipherKeyring(dbKey)
}

// LoadLegacy returns the keyring of the keys that Load uses, in the same
// order (CREDENTIAL_ENC_KEY first, then the database key), or nil when there
// is neither. It never generates a key. With a root key the keyring only
// opens values for the conversion to the data key.
func LoadLegacy(ctx context.Context, secrets *Store, envHexKey string) (*Cipher, error) {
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
		return nil, fmt.Errorf("secretseal key: %w", err)
	}

	if secrets.Sealed() && (envKey != nil || dbKey != nil) {
		// With a root key the data key seals each value; these keys only
		// open values for the conversion to it.
		slog.Info("secretseal: legacy keys only open values for the conversion to the data key",
			"env_key", envKey != nil, "database_key", dbKey != nil)
	}
	switch {
	case envKey != nil && dbKey == nil:
		// Operator opted for env-only key storage; never create a DB key.
		return NewCipherKeyring(envKey)
	case envKey != nil:
		if !secrets.Sealed() {
			slog.Info("secretseal: CREDENTIAL_ENC_KEY active; database key kept for decrypting older values")
		}
		return NewCipherKeyring(envKey, dbKey)
	case dbKey != nil:
		if !secrets.Sealed() {
			slog.Info("secretseal: using the database-stored key", "storage", secrets.StorageNote())
		}
		return NewCipherKeyring(dbKey)
	}
	return nil, nil
}
