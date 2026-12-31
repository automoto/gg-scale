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

// ConversionMarkerName is the server_secrets row that a start writes after
// it sealed each row. From then on a row with a plain value and no sealed
// copy is refused: only a writer outside the server can make one.
const ConversionMarkerName = "server_secrets_converted" //nolint:gosec // row name in server_secrets, not credential material

// markerValue is the known plain value of the conversion marker.
var markerValue = []byte("ggscale server_secrets converted")

// ServerSecretAD is the associated data that binds a sealed server_secrets
// value to its row name, so a sealed value copied into another row does not
// open.
func ServerSecretAD(name string) []byte {
	return []byte("server_secrets:" + name)
}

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
	// ErrPlainAfterConversion means that a row has a plain value and no sealed
	// copy after the conversion marker was written.
	ErrPlainAfterConversion = errors.New("an operator must remove or correct the row by hand: it has a plain value and no sealed copy after the conversion")
	// ErrPlainDataKey means that the data key row has a plain value and no
	// sealed copy. The server never writes this row plain, so a writer
	// outside the server chose the key. The error that wraps it gives the
	// repair, which depends on the conversion marker.
	ErrPlainDataKey = errors.New("the server never writes this row plain, so a writer outside the server chose this key")
	// ErrDataKeyMissing means that the conversion marker exists and the data
	// key row does not. A new data key would leave each value sealed under
	// the lost one unreadable.
	ErrDataKeyMissing = errors.New("restore the row from a backup: the conversion marker exists and the data key row does not, and a new data key would leave each sealed value unreadable")
)

// Store reads and writes server_secrets rows. With a root key, each value is
// sealed under it and the plain column is cleared to NULL. With no root key
// (outside production only) the rows stay plain, as before.
//
// No write uses a lock. Each write names the bytes that it read and reads the
// row again when another writer changed it first.
//
// A row that opens only with SERVER_ENC_KEY_PREVIOUS is sealed again under
// SERVER_ENC_KEY (a rotation). The key check row is the first such row, so a
// host whose new key differs from the key that another host wrote stops
// before it writes any other row.
type Store struct {
	pool *db.Pool
	root *Cipher
	// converted is true when the conversion marker exists and opens.
	converted bool
	// resealed counts the rows that this start sealed again under the new
	// root key.
	resealed int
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

// OpenStore checks the root key against the database, opens or makes the
// data key, then seals each plain row. Call it before any other write of the
// start. With a nil root it only reads: it refuses a database that holds a
// key check row.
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
	// The marker is read once, before the data key step. If another host
	// writes it in between, a plain data key row gets the repair text of
	// "before the marker" here; the next start then gives the "after" text.
	if err := s.readMarker(ctx); err != nil {
		return nil, err
	}
	if err := s.ensureDataKey(ctx); err != nil {
		return nil, err
	}
	if err := s.sealRows(ctx); err != nil {
		return nil, err
	}
	if err := s.writeMarker(ctx); err != nil {
		return nil, err
	}
	s.logRotation()
	return s, nil
}

// logRotation logs the count of rows sealed again, and that the previous key
// is no longer needed: each row now opens with the new key.
func (s *Store) logRotation() {
	if s.resealed > 0 {
		slog.Info("server secrets: rows sealed again under SERVER_ENC_KEY", "count", s.resealed)
	}
	if len(s.root.fallbacks) > 0 {
		slog.Info("server secrets: SERVER_ENC_KEY_PREVIOUS opens no row now; remove it at the next deploy")
	}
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
// the start, and it changes nothing when the row exists. A row that opens
// only with the previous key is sealed again under the new key first. When
// another host wrote the row first, the row is read again: a host that then
// cannot open it stops before it writes any other row.
func (s *Store) checkRootKey(ctx context.Context) error {
	sealed, err := s.seal(KeyCheckSecretName, keyCheckValue)
	if err != nil {
		return fmt.Errorf("server secrets: seal the key check row: %w", err)
	}
	if err := s.pool.InsertSealedServerSecret(ctx, KeyCheckSecretName, sealed); err != nil {
		return fmt.Errorf("server secrets: %w", err)
	}
	for range maxRowReads {
		row, found, err := s.pool.ServerSecretRow(ctx, KeyCheckSecretName)
		if err != nil {
			return fmt.Errorf("server secrets: %w", err)
		}
		if !found || row.ValueEnc == nil {
			return fmt.Errorf("server secrets: row %s: %w", KeyCheckSecretName, ErrNoValue)
		}
		plain, primary, err := s.open(KeyCheckSecretName, row.ValueEnc)
		if err != nil || !bytes.Equal(plain, keyCheckValue) {
			return fmt.Errorf("server secrets: row %s: %w", KeyCheckSecretName, ErrWrongRootKey)
		}
		if primary {
			return nil
		}
		changed, err := s.reseal(ctx, KeyCheckSecretName, row.ValueEnc, plain)
		if err != nil {
			return err
		}
		if changed {
			return nil
		}
	}
	return fmt.Errorf("server secrets: row %s changed during each of %d reads", KeyCheckSecretName, maxRowReads)
}

// reseal writes plain sealed under the new root key in place of oldEnc, the
// copy that opened only with the previous key. changed is false when another
// writer changed the row first; the caller reads it again.
func (s *Store) reseal(ctx context.Context, name string, oldEnc, plain []byte) (bool, error) {
	sealed, err := s.seal(name, plain)
	if err != nil {
		return false, fmt.Errorf("server secrets: seal row %s: %w", name, err)
	}
	changed, err := s.pool.ResealServerSecret(ctx, name, oldEnc, sealed)
	if err != nil || !changed {
		return false, err
	}
	s.resealed++
	return true, nil
}

// readMarker sets converted when the conversion marker exists. A marker that
// does not open stops the start.
func (s *Store) readMarker(ctx context.Context) error {
	row, found, err := s.pool.ServerSecretRow(ctx, ConversionMarkerName)
	if err != nil {
		return fmt.Errorf("server secrets: %w", err)
	}
	if !found {
		return nil
	}
	if err := s.checkMarker(row); err != nil {
		return err
	}
	s.converted = true
	return nil
}

// writeMarker writes the conversion marker after each row is sealed. A crash
// before it leaves no marker, and the next start converts again.
func (s *Store) writeMarker(ctx context.Context) error {
	if s.converted {
		return nil
	}
	sealed, err := s.seal(ConversionMarkerName, markerValue)
	if err != nil {
		return fmt.Errorf("server secrets: seal row %s: %w", ConversionMarkerName, err)
	}
	if err := s.pool.InsertSealedServerSecret(ctx, ConversionMarkerName, sealed); err != nil {
		return fmt.Errorf("server secrets: %w", err)
	}
	return s.readMarker(ctx)
}

func (s *Store) checkMarker(row db.ServerSecretRow) error {
	if row.ValueEnc == nil {
		return fmt.Errorf("server secrets: row %s: %w", ConversionMarkerName, ErrNoValue)
	}
	plain, _, err := s.open(ConversionMarkerName, row.ValueEnc)
	if err != nil || !bytes.Equal(plain, markerValue) {
		return fmt.Errorf("server secrets: row %s: %w", ConversionMarkerName, ErrCannotOpen)
	}
	return nil
}

func (s *Store) seal(name string, plain []byte) ([]byte, error) {
	return s.root.EncryptWithAD(plain, ServerSecretAD(name))
}

// open opens a sealed copy. primary is false when only the previous key
// opens it.
func (s *Store) open(name string, sealed []byte) (plain []byte, primary bool, err error) {
	return s.root.decryptWithADFrom(sealed, ServerSecretAD(name))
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
	sealed, err := s.seal(name, fresh)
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
	// Store.insert seals a new row in the same statement, so a plain data
	// key row never comes from the server, before or after the marker.
	if name == DataKeySecretName {
		return nil, false, fmt.Errorf("server secrets: row %s: %w: %s", name, ErrPlainDataKey, s.plainDataKeyRepair())
	}
	if s.converted {
		return nil, false, fmt.Errorf("server secrets: row %s: %w", name, ErrPlainAfterConversion)
	}
	sealed, err := s.seal(name, row.Value)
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

// plainDataKeyRepair is the repair for a plain data key row. Before the
// conversion no value is sealed under a data key yet, so the next start can
// make a new one. After it, each sealed value needs the key that the row had.
func (s *Store) plainDataKeyRepair() string {
	if s.converted {
		return "find out who wrote it, then restore the row from a backup as the migration role: the conversion marker exists, and a new data key would leave each sealed value unreadable"
	}
	return "find out who wrote it, then delete the row as the migration role before the next start"
}

// settleSealed opens the sealed copy. A plain value beside it (a start that
// stopped between the seal and the clear) is cleared: the sealed copy wins.
// A copy that opens only with the previous key is sealed again under the new
// key, in the same statement that clears a plain value.
func (s *Store) settleSealed(ctx context.Context, name string, row db.ServerSecretRow) ([]byte, bool, error) {
	plain, primary, err := s.open(name, row.ValueEnc)
	if err != nil {
		return nil, false, fmt.Errorf("server secrets: row %s: %w", name, ErrCannotOpen)
	}
	if len(plain) == 0 {
		return nil, false, fmt.Errorf("server secrets: row %s: %w", name, ErrNoValue)
	}
	if !primary {
		changed, err := s.reseal(ctx, name, row.ValueEnc, plain)
		return plain, changed, err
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
