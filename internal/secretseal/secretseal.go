// Package secretseal encrypts stored provider credentials that must be
// replayed to a third party (the Steam Web API key today, the itch key
// later) with AES-256-GCM. It mirrors the two-factor cipher: versioned
// framing, a primary key that seals new values, and decrypt-only fallback
// keys so key rotation never locks stored credentials out. Credentials that
// only verify signatures (custom tokens) store public keys instead and need
// no sealing.
package secretseal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// sealVersion is the frame of a legacy key (CREDENTIAL_ENC_KEY or the
	// database key) and of the root key.
	sealVersion byte = 1
	// dataVersion is the frame of the data key. Each value is bound to its
	// row by associated data.
	dataVersion byte = 2
)

// Cipher seals credential values at rest. A nil *Cipher is valid for read
// helpers (OpenCredential) and means sealing is not configured.
type Cipher struct {
	aead      cipher.AEAD
	fallbacks []cipher.AEAD
	// version is the frame that the cipher writes and the only frame that it
	// opens.
	version byte
	// cursor is the cipher of page cursors, set on the data cipher only.
	cursor *Cipher
}

// ErrNoRow means that Encrypt or Decrypt was called on the cipher of the
// data key, which seals and opens a value only bound to its row (SealRow,
// OpenRow).
var ErrNoRow = errors.New("secretseal: the data key needs the row of the value")

// ErrDataFrameWithoutDataKey means that a host with a legacy key or no key
// read a value sealed under the data key. It is never a plain value.
var ErrDataFrameWithoutDataKey = errors.New("secretseal: the value is sealed under the data key, and this host has no data key")

// NewDataCipher builds the cipher of the data key. It writes and opens only
// frames of the data version, and SealRow and OpenRow bind the row.
func NewDataCipher(dataKey []byte) (*Cipher, error) {
	c, err := NewCipherKeyring(dataKey)
	if err != nil {
		return nil, err
	}
	c.version = dataVersion
	// Page cursors are sealed on each page of a list. A key of their own,
	// derived with its own label, keeps that use out of the random-nonce
	// budget of the data key, which guards the stored secrets.
	cursorKey, err := hkdf.Key(sha256.New, dataKey, nil, "ggscale-page-cursor", dataKeySize)
	if err != nil {
		return nil, err
	}
	if c.cursor, err = NewCipherKeyring(cursorKey); err != nil {
		return nil, err
	}
	c.cursor.version = dataVersion
	return c, nil
}

// CursorCipher returns the cipher of page cursors: a key derived from the
// data key for the data cipher, and c itself for a legacy cipher or none.
func (c *Cipher) CursorCipher() *Cipher {
	if c.IsDataCipher() && c.cursor != nil {
		return c.cursor
	}
	return c
}

// IsDataCipher reports whether c is the cipher of the data key.
func (c *Cipher) IsDataCipher() bool {
	return c != nil && c.version == dataVersion
}

// IsDataFrame reports whether data is a frame of the data key. A legacy frame
// starts with another version byte, and a plain credential is text.
func IsDataFrame(data []byte) bool {
	return len(data) > 0 && data[0] == dataVersion
}

// IsLegacyFrame reports whether data has the shape of a frame of a legacy
// key. It does not say that a key opens it.
func IsLegacyFrame(data []byte) bool {
	return len(data) > 0 && data[0] == sealVersion
}

// RowAD is the associated data that binds a sealed value to its column and
// row: the purpose (table and column) and the row key. A NUL byte separates
// the parts. No part holds a NUL byte (purposes are constants, row keys are
// numbers, UUIDs and config key names), so two lists never give the same
// bytes.
func RowAD(purpose string, rowKey ...string) []byte {
	return []byte(strings.Join(append([]string{purpose}, rowKey...), "\x00"))
}

// SealRow seals a row value. The data cipher binds ad. A legacy cipher writes
// the legacy frame with no associated data, as before.
func (c *Cipher) SealRow(plaintext, ad []byte) ([]byte, error) {
	if !c.IsDataCipher() {
		return c.Encrypt(plaintext)
	}
	if len(ad) == 0 {
		return nil, ErrNoRow
	}
	return c.EncryptWithAD(plaintext, ad)
}

// OpenRow opens a row value that SealRow sealed with the same cipher kind.
// The data cipher refuses empty ad, as SealRow does.
func (c *Cipher) OpenRow(data, ad []byte) ([]byte, error) {
	if !c.IsDataCipher() {
		return c.Decrypt(data)
	}
	if len(ad) == 0 {
		return nil, ErrNoRow
	}
	return c.DecryptWithAD(data, ad)
}

// OpenCredential opens a stored credential. With the data cipher a value
// that does not open is an error: no plain value is valid. With a legacy
// cipher or none, a value that does not open is returned as plain text, as
// before the data key, except a frame of the data key, which is an error.
func (c *Cipher) OpenCredential(data, ad []byte) ([]byte, error) {
	if c.IsDataCipher() {
		return c.DecryptWithAD(data, ad)
	}
	if IsDataFrame(data) {
		return nil, ErrDataFrameWithoutDataKey
	}
	return c.decryptOrPlain(data), nil
}

// NewCipherKeyring builds a Cipher from raw 32-byte keys: the first is the
// primary (encrypts new values), the rest are decrypt-only fallbacks.
func NewCipherKeyring(keys ...[]byte) (*Cipher, error) {
	if len(keys) == 0 {
		return nil, errors.New("secretseal keyring: no keys")
	}
	aeads := make([]cipher.AEAD, 0, len(keys))
	for _, key := range keys {
		if len(key) != 32 {
			return nil, fmt.Errorf("secretseal key: need 32 bytes, got %d", len(key))
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, fmt.Errorf("secretseal key: %w", err)
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, fmt.Errorf("secretseal key: %w", err)
		}
		aeads = append(aeads, aead)
	}
	return &Cipher{aead: aeads[0], fallbacks: aeads[1:], version: sealVersion}, nil
}

func decodeHexKey(hexKey string) ([]byte, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return nil, fmt.Errorf("secretseal key: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("secretseal key: need 32 bytes, got %d", len(key))
	}
	return key, nil
}

// Encrypt seals plaintext as version || nonce || ciphertext, so the schema
// stores a single opaque column.
func (c *Cipher) Encrypt(plaintext []byte) ([]byte, error) {
	if c.IsDataCipher() {
		return nil, ErrNoRow
	}
	return c.EncryptWithAD(plaintext, nil)
}

// EncryptWithAD seals plaintext like Encrypt and binds ad as AES-GCM
// associated data: the value opens only with the same ad. The frame is the
// same, and an empty ad gives the frame of Encrypt. The data cipher refuses
// an empty ad: each of its values is bound to a row.
func (c *Cipher) EncryptWithAD(plaintext, ad []byte) ([]byte, error) {
	if c.IsDataCipher() && len(ad) == 0 {
		return nil, ErrNoRow
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{c.version}, nonce...)
	return c.aead.Seal(out, nonce, plaintext, ad), nil
}

// Decrypt opens data produced by Encrypt, trying the primary key first and
// then each fallback key.
func (c *Cipher) Decrypt(data []byte) ([]byte, error) {
	if c.IsDataCipher() {
		return nil, ErrNoRow
	}
	return c.DecryptWithAD(data, nil)
}

// DecryptWithAD opens data produced by EncryptWithAD with the same ad, trying
// the primary key first and then each fallback key. The data cipher refuses
// an empty ad, as EncryptWithAD does.
func (c *Cipher) DecryptWithAD(data, ad []byte) ([]byte, error) {
	if c.IsDataCipher() && len(ad) == 0 {
		return nil, ErrNoRow
	}
	plaintext, _, err := c.decryptWithADFrom(data, ad)
	return plaintext, err
}

// decryptWithADFrom is DecryptWithAD that also reports whether the primary
// key opened data. false with no error means that only a fallback key did.
func (c *Cipher) decryptWithADFrom(data, ad []byte) (plaintext []byte, primary bool, err error) {
	if len(data) < 1+c.aead.NonceSize() {
		return nil, false, errors.New("secretseal: truncated")
	}
	if data[0] != c.version {
		// The error names no byte of the value: a plain value starts with a
		// byte of the secret.
		return nil, false, errors.New("secretseal: the value is not a frame of this key")
	}
	nonce := data[1 : 1+c.aead.NonceSize()]
	ciphertext := data[1+c.aead.NonceSize():]
	plaintext, err = c.aead.Open(nil, nonce, ciphertext, ad)
	if err == nil {
		return plaintext, true, nil
	}
	for _, fallback := range c.fallbacks {
		if plaintext, fbErr := fallback.Open(nil, nonce, ciphertext, ad); fbErr == nil {
			return plaintext, false, nil
		}
	}
	return nil, false, err
}

// decryptOrPlain returns the decrypted value when data is a sealed frame and
// the input unchanged otherwise. Only OpenCredential calls it, and never for
// the data cipher, which has no plain fallback. It keeps legacy plaintext
// rows (values set before sealing existed, or seeded directly via SQL)
// working, and is safe on a nil receiver. The GCM auth tag makes a false positive on plaintext
// practically impossible.
func (c *Cipher) decryptOrPlain(data []byte) []byte {
	if c == nil {
		return data
	}
	if plaintext, err := c.Decrypt(data); err == nil {
		return plaintext
	}
	return data
}
