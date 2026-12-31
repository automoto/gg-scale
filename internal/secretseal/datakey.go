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

// ensureDataKey opens the data key, or makes it when its row does not exist
// and the conversion marker does not exist. OpenStore calls it before it
// writes the marker, so a store with the marker always has a data key row.
// After the marker a missing row stops the start: a new key would leave each
// value sealed under the lost one unreadable, and the list queries of the
// conversion skip values in the data format, so no report would show it.
func (s *Store) ensureDataKey(ctx context.Context) error {
	key, err := s.Get(ctx, DataKeySecretName)
	if err != nil {
		return err
	}
	if key == nil && s.converted {
		return fmt.Errorf("server secrets: row %s: %w", DataKeySecretName, ErrDataKeyMissing)
	}
	if key == nil {
		fresh := make([]byte, dataKeySize)
		if _, err := rand.Read(fresh); err != nil {
			return fmt.Errorf("data key: %w", err)
		}
		if key, err = s.Ensure(ctx, DataKeySecretName, fresh); err != nil {
			return err
		}
	}
	return checkDataKeySize(key)
}

// LoadDataKey returns the data key from server_secrets, sealed under the
// root key. OpenStore made it or opened it, so a missing row here is an
// error and never a reason to make a new key; nor is a row that does not
// open.
func LoadDataKey(ctx context.Context, secrets *Store) ([]byte, error) {
	if !secrets.Sealed() {
		return nil, errors.New("data key: SERVER_ENC_KEY is not set")
	}
	key, err := secrets.Get(ctx, DataKeySecretName)
	if err != nil {
		return nil, fmt.Errorf("data key: %w", err)
	}
	if key == nil {
		return nil, fmt.Errorf("data key: server secrets: row %s: %w", DataKeySecretName, ErrDataKeyMissing)
	}
	if err := checkDataKeySize(key); err != nil {
		return nil, err
	}
	return key, nil
}

func checkDataKeySize(key []byte) error {
	if len(key) != dataKeySize {
		return fmt.Errorf("data key: stored data key has %d bytes, want %d", len(key), dataKeySize)
	}
	return nil
}
