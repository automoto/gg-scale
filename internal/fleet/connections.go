package fleet

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// connectionPurpose is the purpose part of the associated data of a sealed
// connection credential: the table and the column.
const connectionPurpose = "fleet_connections.credentials"

// connectionFieldKey is the form of a field key of a connection. A key is
// part of the associated data, so it must hold no NUL byte.
var connectionFieldKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// ValidConnectionFieldKey reports whether key has the form of a connection
// field key: ^[a-z][a-z0-9_]{0,63}$.
func ValidConnectionFieldKey(key string) bool {
	return connectionFieldKey.MatchString(key)
}

var (
	// ErrNoDataCipher means that the connection store has no data cipher.
	// Connection credentials are sealed only under the data key, bound to
	// their row.
	ErrNoDataCipher = errors.New("fleet: fleet connections need the data key: set SERVER_ENC_KEY")
	// ErrBadConnectionField is a field key that is not of the form
	// ^[a-z][a-z0-9_]{0,63}$.
	ErrBadConnectionField = errors.New("fleet: a connection field key is not valid")
	// ErrCredentialsNotOpened means that a stored credential of a connection
	// does not open for its project, connection and field. It is never read
	// as a plain value.
	ErrCredentialsNotOpened = errors.New("fleet: a sealed credential of the connection does not open")
	// ErrConnectionNotFound is a connection that is not live in the project,
	// or not visible to the tenant.
	ErrConnectionNotFound = errors.New("fleet: connection not found")
	// ErrProjectNotFound is a project that is not a live project of the
	// tenant.
	ErrProjectNotFound = errors.New("fleet: project not found")
	// ErrConnectionDeleted is a deleted connection: its credentials are
	// gone, so no call may use it. It is also ErrConnectionNotFound.
	ErrConnectionDeleted = fmt.Errorf("fleet: the connection is deleted and has no credentials: %w", ErrConnectionNotFound)
)

// Secrets holds the opened credential values of a connection, by field key.
// Each way to print, log or encode it writes only the keys, so a %v of a
// Connection or a log call shows no value. Use the map itself only to build
// the request of one plugin call.
type Secrets map[string]string

// Keys returns the field keys in order.
func (s Secrets) Keys() []string {
	return slices.Sorted(maps.Keys(s))
}

// String writes the keys only.
func (s Secrets) String() string {
	return "Secrets" + fmt.Sprint(s.Keys())
}

// GoString writes the keys only.
func (s Secrets) GoString() string {
	return s.String()
}

// Format writes the keys only, for every verb.
func (s Secrets) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, s.String())
}

// LogValue logs the keys only.
func (s Secrets) LogValue() slog.Value {
	return slog.AnyValue(s.Keys())
}

// MarshalJSON writes the keys only.
func (s Secrets) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.Keys())
}

// Connection is a fleet backend connection of a project. Secrets is nil
// until ConnectionStore.Open fills it, right before a plugin call.
type Connection struct {
	ID            int64
	Version       int64
	LockedVersion int64
	TenantID      int64
	ProjectID     int64
	Name          string
	Plugin        string
	Settings      map[string]string
	// SecretKeys are the keys of the stored credentials, in order. It is
	// known without opening them.
	SecretKeys []string
	Secrets    Secrets
	// AllowedCIDRs is the address allow-list of the host
	// (FLEET_CONNECTION_ALLOWED_CIDRS), as the plugin side reads it from the
	// request. The host sends its own list and ignores this value.
	AllowedCIDRs []string
	// AllowedPorts are the ports that an address may name
	// (FLEET_CONNECTION_ALLOWED_PORTS), as the plugin side reads them from
	// the request; pass them as netguard.Policy.Ports. The host sends its
	// own list and ignores this value.
	AllowedPorts    []uint16
	HealthClass     string
	HealthCheckedAt *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	DeletedAt       *time.Time

	// sealed is the stored credentials column. It is behind a pointer so
	// that fmt and slog print an address, not the sealed bytes.
	sealed *sealedColumn
}

// sealedColumn holds the stored credentials column of a connection.
type sealedColumn struct {
	raw []byte
}

// bytes returns the stored column, or nil when the connection has none.
func (s *sealedColumn) bytes() []byte {
	if s == nil {
		return nil
	}
	return s.raw
}

// ConnectionCreate is the input of ConnectionStore.Create.
type ConnectionCreate struct {
	ProjectID int64
	Name      string
	Plugin    string
	Settings  map[string]string
	Secrets   Secrets
}

// ConnectionStore seals and opens the credentials of fleet connections. It
// needs the data cipher: each value is bound to its project, connection and
// field, and no other format is valid.
type ConnectionStore struct {
	pool   *db.Pool
	cipher *secretseal.Cipher
}

// NewConnectionStore returns a store that seals with cipher. It refuses a
// cipher that is not the data cipher, nil included.
func NewConnectionStore(pool *db.Pool, cipher *secretseal.Cipher) (*ConnectionStore, error) {
	if !cipher.IsDataCipher() {
		return nil, ErrNoDataCipher
	}
	return &ConnectionStore{pool: pool, cipher: cipher}, nil
}

// Create inserts a connection of a live project of the tenant. The id is
// taken from the sequence before the seal, and the insert is in the same
// transaction, so no row is stored with a value sealed for another id. It
// does no authorization, no limit check and no audit: the caller adds them
// in the same transaction.
func (s *ConnectionStore) Create(ctx context.Context, tenantID int64, in ConnectionCreate) (*Connection, error) {
	var out *Connection
	err := s.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		c, err := s.createTx(ctx, tx, in)
		out = c
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("fleet: create connection: %w", err)
	}
	return out, nil
}

func (s *ConnectionStore) createTx(ctx context.Context, tx pgx.Tx, in ConnectionCreate) (*Connection, error) {
	settings, err := json.Marshal(nonNil(in.Settings))
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(tx)
	id, err := q.NextFleetConnectionID(ctx)
	if err != nil {
		return nil, err
	}
	credentials, err := sealCredentials(s.cipher, in.ProjectID, id, in.Secrets)
	if err != nil {
		return nil, err
	}
	row, err := q.CreateFleetConnection(ctx, sqlcgen.CreateFleetConnectionParams{
		ID: id, ProjectID: in.ProjectID, Name: in.Name, Plugin: in.Plugin, Settings: settings, Credentials: credentials,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConnectionNotFound
	}
	if err != nil {
		return nil, connectionNameError(err)
	}
	return connectionRowToModel(row)
}

// Get returns a live connection of the project, with its credentials still
// sealed. A connection of another project or tenant is ErrConnectionNotFound.
func (s *ConnectionStore) Get(ctx context.Context, projectID, id int64) (*Connection, error) {
	var out *Connection
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		row, err := sqlcgen.New(tx).GetFleetConnection(ctx, sqlcgen.GetFleetConnectionParams{ProjectID: projectID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConnectionNotFound
		}
		if err != nil {
			return err
		}
		out, err = connectionRowToModel(row)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetForStop returns a connection of the project also when it is deleted. A
// stop uses the connection of its allocation row; Open then refuses a deleted
// one, so the stop fails and the row stays.
func (s *ConnectionStore) GetForStop(ctx context.Context, projectID, id int64) (*Connection, error) {
	var out *Connection
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		row, err := sqlcgen.New(tx).GetFleetConnectionForStop(ctx, sqlcgen.GetFleetConnectionForStopParams{ProjectID: projectID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConnectionNotFound
		}
		if err != nil {
			return err
		}
		out, err = connectionRowToModel(row)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Open fills c.Secrets from the credentials that c was read with. A value
// that does not open for the project, connection and field of c is
// ErrCredentialsNotOpened, and c.Secrets stays nil. A deleted connection is
// ErrConnectionDeleted: a call with its empty credentials could reach a plugin
// that falls back to the credentials of its platform cluster.
func (s *ConnectionStore) Open(c *Connection) error {
	if c == nil {
		return ErrConnectionNotFound
	}
	if c.DeletedAt != nil {
		return ErrConnectionDeleted
	}
	secrets, err := openCredentials(s.cipher, c.ProjectID, c.ID, c.sealed.bytes())
	if err != nil {
		return err
	}
	c.Secrets = secrets
	return nil
}

func connectionRowToModel(row sqlcgen.FleetConnection) (*Connection, error) {
	settings, err := decodeFleetConfig(row.Settings)
	if err != nil {
		return nil, fmt.Errorf("fleet: connection settings: %w", err)
	}
	var credentials map[string]string
	if err := json.Unmarshal(row.Credentials, &credentials); err != nil {
		return nil, ErrCredentialsNotOpened
	}
	c := &Connection{
		ID:            row.ID,
		Version:       row.Version,
		LockedVersion: row.LockedVersion,
		TenantID:      row.TenantID,
		ProjectID:     row.ProjectID,
		Name:          row.Name,
		Plugin:        row.Plugin,
		Settings:      settings,
		SecretKeys:    slices.Sorted(maps.Keys(credentials)),
		CreatedAt:     row.CreatedAt.Time,
		UpdatedAt:     row.UpdatedAt.Time,
		sealed:        &sealedColumn{raw: row.Credentials},
	}
	if row.HealthClass != nil {
		c.HealthClass = *row.HealthClass
	}
	if row.HealthCheckedAt.Valid {
		t := row.HealthCheckedAt.Time
		c.HealthCheckedAt = &t
	}
	if row.DeletedAt.Valid {
		t := row.DeletedAt.Time
		c.DeletedAt = &t
	}
	return c, nil
}

// connectionAD binds a sealed credential to its project, connection and
// field. A value copied to another connection, project or field does not
// open there. It is never empty.
func connectionAD(projectID, connectionID int64, key string) []byte {
	return secretseal.RowAD(connectionPurpose, strconv.FormatInt(projectID, 10), strconv.FormatInt(connectionID, 10), key)
}

// sealCredentials returns the stored JSON of the credentials: each value is
// the data prefix and the base64 of its frame under the data key.
func sealCredentials(cipher *secretseal.Cipher, projectID, connectionID int64, secrets Secrets) ([]byte, error) {
	if !cipher.IsDataCipher() {
		return nil, ErrNoDataCipher
	}
	if projectID <= 0 || connectionID <= 0 {
		return nil, errors.New("fleet: a connection credential needs the project and connection id")
	}
	stored := make(map[string]string, len(secrets))
	for key, value := range secrets {
		if !connectionFieldKey.MatchString(key) {
			return nil, ErrBadConnectionField
		}
		frame, err := cipher.EncryptWithAD([]byte(value), connectionAD(projectID, connectionID, key))
		if err != nil {
			return nil, fmt.Errorf("fleet: seal credential %s: %w", key, err)
		}
		stored[key] = dataValuePrefix + base64.StdEncoding.EncodeToString(frame)
	}
	return json.Marshal(stored)
}

// openCredentials opens the stored credentials of a connection. Only a value
// sealed under the data key for this project, connection and field is
// valid. There is no second try with other associated data, and a value
// that does not open is an error, never plain text. The error names the
// field key, never a byte of the value.
func openCredentials(cipher *secretseal.Cipher, projectID, connectionID int64, raw []byte) (Secrets, error) {
	if !cipher.IsDataCipher() {
		return nil, ErrNoDataCipher
	}
	var stored map[string]string
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, ErrCredentialsNotOpened
	}
	out := make(Secrets, len(stored))
	for key, value := range stored {
		if !connectionFieldKey.MatchString(key) {
			return nil, ErrCredentialsNotOpened
		}
		plain, err := openCredential(cipher, connectionAD(projectID, connectionID, key), value)
		if err != nil {
			return nil, fmt.Errorf("%w: field %s", ErrCredentialsNotOpened, key)
		}
		out[key] = plain
	}
	return out, nil
}

func openCredential(cipher *secretseal.Cipher, ad []byte, value string) (string, error) {
	encoded, found := strings.CutPrefix(value, dataValuePrefix)
	if !found {
		return "", errValueNotFrame
	}
	frame, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", errValueNotBase64
	}
	if !secretseal.IsDataFrame(frame) {
		return "", errValueNotFrame
	}
	plain, err := cipher.DecryptWithAD(frame, ad)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
