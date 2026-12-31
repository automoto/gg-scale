package controlpanel

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"log/slog"
	"time"

	"github.com/automoto/gg-scale/internal/secretseal"
)

const (
	// CSRFKeySize is the size of the key of the CSRF token.
	CSRFKeySize = 32
	// csrfKeySecretName is the server_secrets row of the key. The row is
	// sealed under the root key when one is set.
	csrfKeySecretName = "control_panel_csrf_key"
	// csrfPurpose separates this HMAC from each other use of the key.
	csrfPurpose = "ggscale control panel csrf token"
	// csrfInputSize is the size of the session fields of the HMAC input:
	// the id, the created_at time in microseconds and the refresh hash.
	csrfInputSize = 8 + 8 + sha256.Size
)

// CSRFToken computes the CSRF token of a control panel session from the
// fields of its row that never change: the id, created_at and the refresh
// hash. The input is the purpose label, a NUL byte, then the three fields at
// fixed widths, so two sessions never give the same bytes. It returns ""
// when the key or the refresh hash has the wrong size, and a request then
// fails the CSRF check.
func CSRFToken(key []byte, sessionID int64, createdAt time.Time, refreshHash []byte) string {
	if len(key) != CSRFKeySize || len(refreshHash) != sha256.Size {
		return ""
	}
	input := make([]byte, 0, len(csrfPurpose)+1+csrfInputSize)
	input = append(input, csrfPurpose...)
	input = append(input, 0)
	input = binary.BigEndian.AppendUint64(input, uint64(sessionID))             //nolint:gosec // G115: the bits of the id, not its value
	input = binary.BigEndian.AppendUint64(input, uint64(createdAt.UnixMicro())) //nolint:gosec // G115: the bits of the time, not its value
	input = append(input, refreshHash...)
	mac := hmac.New(sha256.New, key)
	mac.Write(input)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// LoadCSRFKey returns the key of the CSRF token. The first start makes 32
// random bytes in its own server_secrets row, and each other start reads the
// same row, so each host computes the same token.
func LoadCSRFKey(ctx context.Context, secrets *secretseal.Store) ([]byte, error) {
	stored, err := secrets.Get(ctx, csrfKeySecretName)
	if err != nil {
		return nil, fmt.Errorf("control panel csrf key: %w", err)
	}
	if stored == nil {
		fresh := make([]byte, CSRFKeySize)
		if _, err := rand.Read(fresh); err != nil {
			return nil, fmt.Errorf("control panel csrf key: generate: %w", err)
		}
		stored, err = secrets.Ensure(ctx, csrfKeySecretName, fresh)
		if err != nil {
			return nil, fmt.Errorf("control panel csrf key: %w", err)
		}
		slog.Info("control panel: generated the csrf key into the database", "storage", secrets.StorageNote())
	}
	if len(stored) != CSRFKeySize {
		return nil, fmt.Errorf("control panel csrf key: stored key has %d bytes, want %d", len(stored), CSRFKeySize)
	}
	return stored, nil
}
