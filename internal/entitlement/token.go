package entitlement

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"

	"github.com/automoto/gg-scale/internal/db"
)

// tokenSecretName is the server_secrets row holding the auto-generated
// entitlement API bearer token.
const tokenSecretName = "entitlement_api_token" //nolint:gosec // row name in server_secrets, not credential material

// LoadToken resolves the entitlement API bearer token at boot. With
// ENTITLEMENT_API_TOKEN set, that value wins and the database is never
// touched. With no env token, the stored token is used — generated and
// persisted on first boot so the API works with zero configuration.
// Generation is race-safe across instances (INSERT ... ON CONFLICT DO
// NOTHING, then read back the winner). Same pattern as twofactor.Load.
func LoadToken(ctx context.Context, pool *db.Pool, envToken string) (string, error) {
	if envToken != "" {
		return envToken, nil
	}
	stored, err := pool.ServerSecret(ctx, tokenSecretName)
	if err != nil {
		return "", fmt.Errorf("entitlement token: %w", err)
	}
	if len(stored) > 0 {
		slog.Info("entitlement api: using the database-stored token; set ENTITLEMENT_API_TOKEN to keep it out of DB backups")
		return string(stored), nil
	}

	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return "", fmt.Errorf("entitlement token: %w", err)
	}
	stored, err = pool.EnsureServerSecret(ctx, tokenSecretName, []byte(hex.EncodeToString(fresh)))
	if err != nil {
		return "", fmt.Errorf("entitlement token: %w", err)
	}
	if len(stored) == 0 {
		return "", errors.New("entitlement token: missing after insert")
	}
	slog.Info("entitlement api: generated a bearer token into server_secrets; the billing service presents it as Authorization: Bearer <token>",
		"secret_name", tokenSecretName)
	return string(stored), nil
}
