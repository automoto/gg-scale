package secretseal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/automoto/gg-scale/internal/db"
)

// KeyCheckSecretName is the server_secrets row that holds a known value
// sealed under the root key. A start that cannot open it stops before it
// writes anything else, so two root keys never seal the same store.
const KeyCheckSecretName = "server_enc_key_check" //nolint:gosec // row name in server_secrets, not credential material

// keyCheckValue is the known plain value of the key check row.
var keyCheckValue = []byte("ggscale server_secrets key check")

// maxRowReads limits how many times one row is read again after another
// writer changed it between the read and the write.
const maxRowReads = 5

var (
	// ErrWrongRootKey means that the root keys do not open the key check row:
	// the store is sealed under another key.
	ErrWrongRootKey = errors.New("SERVER_ENC_KEY does not open this database: it was sealed under another root key")
	// ErrCannotOpen means that no configured root key opens a sealed row. It
	// is never handled as "no value", so a start never replaces a secret that
	// it cannot read.
	ErrCannotOpen = errors.New("SERVER_ENC_KEY and SERVER_ENC_KEY_PREVIOUS do not open the row")
	// ErrSealedWithoutKey means that the database holds sealed rows and no
	// root key is configured.
	ErrSealedWithoutKey = errors.New("the row is sealed under a root key and SERVER_ENC_KEY is not set")
	// ErrNoValue means that the row exists but holds neither a value nor a
	// sealed copy.
	ErrNoValue = errors.New("the row exists but has no value")
)

// Store reads and writes server_secrets rows. With a root key, each value is
// sealed under it and the plain column is cleared to NULL. With no root key
// (outside production only) the rows stay plain, as before.
//
// No write uses a lock. Each write names the bytes that it read and reads the
// row again when another writer changed it first.
type Store struct {
	pool *db.Pool
	root *Cipher
}

// RootKeyring builds the root key cipher from SERVER_ENC_KEY and the
// decrypt-only SERVER_ENC_KEY_PREVIOUS. It returns nil when no key is set.
func RootKeyring(keyHex, previousHex string) (*Cipher, error) {
	if keyHex == "" {
		return nil, nil
	}
	// The errors do not wrap the decode error, which names a character of
	// the key.
	key, err := decodeHexKey(keyHex)
	if err != nil {
		return nil, errors.New("SERVER_ENC_KEY: must be 64 hex characters (32 bytes)")
	}
	if previousHex == "" {
		return NewCipherKeyring(key)
	}
	previous, err := decodeHexKey(previousHex)
	if err != nil {
		return nil, errors.New("SERVER_ENC_KEY_PREVIOUS: must be 64 hex characters (32 bytes)")
	}
	return NewCipherKeyring(key, previous)
}

// OpenStore checks the root key against the database, then seals each plain
// row. Call it before any other write of the start. With a nil root it only
// reads: it refuses a database that holds a key check row.
func OpenStore(ctx context.Context, pool *db.Pool, root *Cipher) (*Store, error) {
	s := &Store{pool: pool, root: root}
	if root == nil {
		if err := s.refuseSealedStore(ctx); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err := s.checkRootKey(ctx); err != nil {
		return nil, err
	}
	if err := s.sealRows(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Sealed reports whether the store seals values under a root key.
func (s *Store) Sealed() bool {
	return s.root != nil
}

// StorageNote says in a log line how a key in server_secrets is kept.
func (s *Store) StorageNote() string {
	if s.Sealed() {
		return "sealed under SERVER_ENC_KEY"
	}
	return "plain in the database: set SERVER_ENC_KEY to seal it"
}

// checkRootKey writes the key check row if it does not exist, then opens the
// row that is stored. INSERT ... ON CONFLICT DO NOTHING is the first write of
// the start, and it changes nothing when the row exists.
func (s *Store) checkRootKey(ctx context.Context) error {
	sealed, err := s.root.Encrypt(keyCheckValue)
	if err != nil {
		return fmt.Errorf("server secrets: seal the key check row: %w", err)
	}
	if err := s.pool.InsertSealedServerSecret(ctx, KeyCheckSecretName, sealed); err != nil {
		return fmt.Errorf("server secrets: %w", err)
	}
	row, found, err := s.pool.ServerSecretRow(ctx, KeyCheckSecretName)
	if err != nil {
		return fmt.Errorf("server secrets: %w", err)
	}
	if !found || row.ValueEnc == nil {
		return fmt.Errorf("server secrets: row %s: %w", KeyCheckSecretName, ErrNoValue)
	}
	plain, err := s.root.Decrypt(row.ValueEnc)
	if err != nil || !bytes.Equal(plain, keyCheckValue) {
		return fmt.Errorf("server secrets: row %s: %w", KeyCheckSecretName, ErrWrongRootKey)
	}
	return nil
}

func (s *Store) refuseSealedStore(ctx context.Context) error {
	_, found, err := s.pool.ServerSecretRow(ctx, KeyCheckSecretName)
	if err != nil {
		return fmt.Errorf("server secrets: %w", err)
	}
	if found {
		return fmt.Errorf("server secrets: row %s: %w", KeyCheckSecretName, ErrSealedWithoutKey)
	}
	return nil
}

// sealRows opens each row that has content: it seals a plain value, clears a
// plain value that has a sealed copy, and stops on a sealed copy that no key
// opens. It does not depend on a loader: a row that no loader reads in this
// start (an env key is set, or the feature is off) is sealed too.
func (s *Store) sealRows(ctx context.Context) error {
	names, err := s.pool.ServerSecretNamesWithContent(ctx)
	if err != nil {
		return fmt.Errorf("server secrets: %w", err)
	}
	for _, name := range names {
		if _, err := s.Get(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// Get returns the value stored under name, or nil when the row does not
// exist. A row that exists and cannot give a value is an error, never nil:
// only a missing row lets the caller generate a new secret.
func (s *Store) Get(ctx context.Context, name string) ([]byte, error) {
	for range maxRowReads {
		row, found, err := s.pool.ServerSecretRow(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("server secrets: %w", err)
		}
		if !found {
			return nil, nil
		}
		value, done, err := s.settle(ctx, name, row)
		if err != nil {
			return nil, err
		}
		if done {
			return value, nil
		}
	}
	return nil, fmt.Errorf("server secrets: row %s changed during each of %d reads", name, maxRowReads)
}

// Ensure stores fresh under name unless the row exists, then returns the
// stored value. It reads the row back: another start can win the insert, and
// each start must use the same value.
func (s *Store) Ensure(ctx context.Context, name string, fresh []byte) ([]byte, error) {
	if len(fresh) == 0 {
		return nil, fmt.Errorf("server secrets: row %s: refuse to store an empty value", name)
	}
	if err := s.insert(ctx, name, fresh); err != nil {
		return nil, err
	}
	stored, err := s.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, fmt.Errorf("server secrets: row %s missing after insert", name)
	}
	return stored, nil
}

func (s *Store) insert(ctx context.Context, name string, fresh []byte) error {
	if s.root == nil {
		if err := s.pool.InsertServerSecret(ctx, name, fresh); err != nil {
			return fmt.Errorf("server secrets: %w", err)
		}
		return nil
	}
	sealed, err := s.root.Encrypt(fresh)
	if err != nil {
		return fmt.Errorf("server secrets: seal row %s: %w", name, err)
	}
	if err := s.pool.InsertSealedServerSecret(ctx, name, sealed); err != nil {
		return fmt.Errorf("server secrets: %w", err)
	}
	return nil
}

// settle returns the value of a row that was read. With a root key it also
// moves the row to its final state: sealed, with a NULL plain value. done is
// false when another writer changed the row first; the caller reads again.
func (s *Store) settle(ctx context.Context, name string, row db.ServerSecretRow) (value []byte, done bool, err error) {
	if s.root == nil {
		return s.settlePlain(name, row)
	}
	if row.ValueEnc != nil {
		return s.settleSealed(ctx, name, row)
	}
	if len(row.Value) == 0 {
		return nil, false, fmt.Errorf("server secrets: row %s: %w", name, ErrNoValue)
	}
	sealed, err := s.root.Encrypt(row.Value)
	if err != nil {
		return nil, false, fmt.Errorf("server secrets: seal row %s: %w", name, err)
	}
	changed, err := s.pool.SealServerSecret(ctx, name, row.Value, sealed)
	if err != nil || !changed {
		return nil, false, err
	}
	slog.Info("server secrets: sealed a plain value and cleared it", "row", name)
	return row.Value, true, nil
}

// settleSealed opens the sealed copy. A plain value beside it (a start that
// stopped between the seal and the clear) is cleared: the sealed copy wins.
func (s *Store) settleSealed(ctx context.Context, name string, row db.ServerSecretRow) ([]byte, bool, error) {
	plain, err := s.root.Decrypt(row.ValueEnc)
	if err != nil {
		return nil, false, fmt.Errorf("server secrets: row %s: %w", name, ErrCannotOpen)
	}
	if len(plain) == 0 {
		return nil, false, fmt.Errorf("server secrets: row %s: %w", name, ErrNoValue)
	}
	if row.Value == nil {
		return plain, true, nil
	}
	changed, err := s.pool.ClearServerSecretValue(ctx, name, row.ValueEnc)
	if err != nil || !changed {
		return nil, false, err
	}
	slog.Info("server secrets: cleared a plain value that had a sealed copy", "row", name)
	return plain, true, nil
}

func (s *Store) settlePlain(name string, row db.ServerSecretRow) ([]byte, bool, error) {
	if row.ValueEnc != nil {
		return nil, false, fmt.Errorf("server secrets: row %s: %w", name, ErrSealedWithoutKey)
	}
	if len(row.Value) == 0 {
		return nil, false, fmt.Errorf("server secrets: row %s: %w", name, ErrNoValue)
	}
	return row.Value, true, nil
}
