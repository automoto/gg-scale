package billing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"

	"github.com/automoto/gg-scale/internal/db"
)

// keySecretName is the server_secrets row holding the auto-generated handoff
// HMAC key.
const keySecretName = "billing_handoff_key" //nolint:gosec // row name in server_secrets, not credential material

// LoadHandoffKey resolves the handoff HMAC key at boot. BILLING_HANDOFF_KEY
// (32-byte hex) wins when set and must then also be configured on the billing
// service; otherwise the stored key is used — generated on first boot, race-
// safe across instances (twofactor.Load pattern). Only in-flight upgrade
// links are invalidated by a key change.
func LoadHandoffKey(ctx context.Context, pool *db.Pool, envHexKey string) ([]byte, error) {
	if envHexKey != "" {
		key, err := hex.DecodeString(envHexKey)
		if err != nil {
			return nil, fmt.Errorf("billing handoff key: %w", err)
		}
		return key, nil
	}
	key, err := pool.ServerSecret(ctx, keySecretName)
	if err != nil {
		return nil, fmt.Errorf("billing handoff key: %w", err)
	}
	if key != nil {
		return key, nil
	}

	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("billing handoff key: %w", err)
	}
	key, err = pool.EnsureServerSecret(ctx, keySecretName, fresh)
	if err != nil {
		return nil, fmt.Errorf("billing handoff key: %w", err)
	}
	slog.Info("billing: generated a handoff key into server_secrets; the billing service needs the same key to verify upgrade tokens",
		"secret_name", keySecretName)
	return key, nil
}
