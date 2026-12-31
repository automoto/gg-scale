package secretseal

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
)

// DataKeySecretName is the server_secrets row of the data key. The root key
// seals only server_secrets rows; the data key seals the row data (TOTP
// secrets, provider credentials, fleet config values).
const DataKeySecretName = "data_enc_key" //nolint:gosec // row name in server_secrets, not credential material

const dataKeySize = 32

// LoadDataKey returns the data key from server_secrets, sealed under the
// root key. It generates a key only when the row does not exist: a row that
// does not open is an error, never a reason to make a new key, because that
// would lose each row sealed under the old one.
func LoadDataKey(ctx context.Context, secrets *Store) ([]byte, error) {
	if !secrets.Sealed() {
		return nil, errors.New("data key: SERVER_ENC_KEY is not set")
	}
	key, err := secrets.Get(ctx, DataKeySecretName)
	if err != nil {
		return nil, fmt.Errorf("data key: %w", err)
	}
	if key == nil {
		fresh := make([]byte, dataKeySize)
		if _, err := rand.Read(fresh); err != nil {
			return nil, fmt.Errorf("data key: %w", err)
		}
		if key, err = secrets.Ensure(ctx, DataKeySecretName, fresh); err != nil {
			return nil, fmt.Errorf("data key: %w", err)
		}
	}
	if len(key) != dataKeySize {
		return nil, fmt.Errorf("data key: stored data key has %d bytes, want %d", len(key), dataKeySize)
	}
	return key, nil
}
