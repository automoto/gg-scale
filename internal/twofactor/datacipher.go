package twofactor

import (
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"

	"github.com/automoto/gg-scale/internal/secretseal"
)

// The purposes that bind a TOTP secret to its table and row.
const (
	controlPanelSecretPurpose  = "control_panel_user_totp.secret_enc"
	playerAccountSecretPurpose = "player_account_totp.secret_enc"
)

// errLegacyCall means a legacy method was called on the cipher of the data
// key, which only seals and opens a secret bound to its row.
var errLegacyCall = errors.New("two-factor secret: the data key needs the row of the secret")

// ControlPanelSecretAD binds a TOTP secret to its control panel user.
func ControlPanelSecretAD(userID int64) []byte {
	return secretseal.RowAD(controlPanelSecretPurpose, strconv.FormatInt(userID, 10))
}

// PlayerAccountSecretAD binds a TOTP secret to its player account.
func PlayerAccountSecretAD(accountID uuid.UUID) []byte {
	return secretseal.RowAD(playerAccountSecretPurpose, accountID.String())
}

// NewDataCipher builds the cipher of the data key: it seals each TOTP secret
// bound to its row, and derives the pending-cookie key from the data key, so
// the key does not depend on a legacy key that a later release removes.
func NewDataCipher(dataKey []byte) (*Cipher, error) {
	data, err := secretseal.NewDataCipher(dataKey)
	if err != nil {
		return nil, fmt.Errorf("two-factor data key: %w", err)
	}
	pendingKey, err := hkdf.Key(sha256.New, dataKey, nil, "ggscale-2fa-pending-data-key", 32)
	if err != nil {
		return nil, fmt.Errorf("two-factor data key: %w", err)
	}
	return &Cipher{data: data, pendingKey: pendingKey}, nil
}

// EncryptFor seals a TOTP secret of the row that ad names. The data cipher
// binds ad. A legacy cipher writes the legacy frame, as before.
func (c *Cipher) EncryptFor(plaintext, ad []byte) ([]byte, error) {
	if c.data != nil {
		return c.data.SealRow(plaintext, ad)
	}
	return c.Encrypt(plaintext)
}

// DecryptFor opens a TOTP secret of the row that ad names. The data cipher
// opens only the data frame of that row.
func (c *Cipher) DecryptFor(data, ad []byte) ([]byte, error) {
	if c.data != nil {
		return c.data.OpenRow(data, ad)
	}
	return c.Decrypt(data)
}

// ConvertSecret returns a stored TOTP secret in the frame of the data key.
// changed is false when it already is. A legacy frame must open with legacy
// (the keys that the release before the data key tried, in the same order).
// Any other value is an error: it is never taken as a plain secret.
func ConvertSecret(legacy, data *Cipher, stored, ad []byte) (converted []byte, changed bool, err error) {
	if secretseal.IsDataFrame(stored) {
		if _, err := data.DecryptFor(stored, ad); err != nil {
			return nil, false, fmt.Errorf("two-factor secret: the data key does not open it: %w", err)
		}
		return stored, false, nil
	}
	if !secretseal.IsLegacyFrame(stored) {
		return nil, false, errors.New("two-factor secret: not a sealed frame")
	}
	if legacy == nil {
		return nil, false, errors.New("two-factor secret: no legacy key to open it")
	}
	plain, err := legacy.Decrypt(stored)
	if err != nil {
		return nil, false, fmt.Errorf("two-factor secret: no legacy key opens it: %w", err)
	}
	converted, err = data.EncryptFor(plain, ad)
	if err != nil {
		return nil, false, err
	}
	return converted, true, nil
}
