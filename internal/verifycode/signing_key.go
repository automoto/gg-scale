package verifycode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"

	"github.com/automoto/gg-scale/internal/db"
)

const (
	// SigningKeySize is the required email-verification cookie HMAC key size.
	SigningKeySize = 32

	signingKeySecretName = "email_verify_signing_key_v1" //nolint:gosec // row name, not credential material
)

// LoadSigningKey resolves the shared player/control-panel verification-cookie
// key. An external key wins and leaves no database copy. Otherwise the first
// process generates a versioned server_secrets row and concurrent processes
// read back the same winning value.
func LoadSigningKey(ctx context.Context, pool *db.Pool, envHex string) ([]byte, error) {
	if envHex != "" {
		return decodeSigningKey(envHex)
	}

	stored, err := pool.ServerSecret(ctx, signingKeySecretName)
	if err != nil {
		return nil, fmt.Errorf("email verify signing key: %w", err)
	}
	if stored != nil {
		if len(stored) != SigningKeySize {
			return nil, fmt.Errorf("email verify signing key: stored key has %d bytes, want %d", len(stored), SigningKeySize)
		}
		slog.Info("email verification: using the database-stored signing key; set EMAIL_VERIFY_SIGNING_KEY to keep it out of DB backups")
		return stored, nil
	}

	fresh := make([]byte, SigningKeySize)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("email verify signing key: generate: %w", err)
	}
	stored, err = pool.EnsureServerSecret(ctx, signingKeySecretName, fresh)
	if err != nil {
		return nil, fmt.Errorf("email verify signing key: %w", err)
	}
	if len(stored) != SigningKeySize {
		return nil, fmt.Errorf("email verify signing key: stored key has %d bytes, want %d", len(stored), SigningKeySize)
	}
	slog.Info("email verification: generated a signing key into the database; set EMAIL_VERIFY_SIGNING_KEY to keep it out of DB backups")
	return stored, nil
}

func decodeSigningKey(raw string) ([]byte, error) {
	key, err := hex.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("email verify signing key: decode: %w", err)
	}
	if len(key) != SigningKeySize {
		return nil, fmt.Errorf("email verify signing key: got %d bytes, want %d", len(key), SigningKeySize)
	}
	return key, nil
}
