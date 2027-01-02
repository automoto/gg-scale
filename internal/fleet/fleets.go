package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// Fleet is an operator-defined template that allocations are drawn from. It
// captures the backend-specific recipe (Agones fleet name+selector labels or
// opaque plugin config) under a project-scoped name. Allocations reference a
// Fleet by id; the matchmaker API and SDK identify a Fleet by its
// project-scoped Name.
//
// Config is the per-backend payload, flattened to a string map. For the
// Agones plugin the keys are "namespace" (optional override), "fleet_name",
// and any selector labels passed under "selector.<key>" entries. Plugin
// templates are free-form and pass through verbatim to the plugin RPC.
type Fleet struct {
	ID        int64
	TenantID  int64
	ProjectID int64
	Name      string
	Backend   string
	Config    map[string]string
	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt *time.Time
	// ConnectionID is the project fleet connection that the fleet uses. nil
	// means the platform default backend.
	ConnectionID *int64

	// configErr is ErrConfigNotOpened when a sealed plugin config value did
	// not open, ErrConfigForOtherTarget when it did not open for a fleet on a
	// connection, or ErrConfigNotOpened when an Agones config has a sealed
	// value (see blankSealed); Config then has an empty value for that key.
	configErr error
	// sealTarget is the target that the config was opened for (see
	// connectionSealTarget): "" for the platform default.
	sealTarget string
}

// OpenedConfig returns the config for a use that needs the values: an
// allocation, a plugin cleanup, or a write that keeps a stored value. It
// returns the error of a sealed value that did not open, and logs the fleet
// id.
func (f *Fleet) OpenedConfig(ctx context.Context) (map[string]string, error) {
	if f.configErr != nil {
		slog.ErrorContext(ctx, "fleet: a sealed config value does not open for the target of the fleet; enter the fleet config again, or check SERVER_ENC_KEY (or CREDENTIAL_ENC_KEY when SERVER_ENC_KEY is not set)", "fleet_id", f.ID)
		return nil, f.configErr
	}
	return f.Config, nil
}

// NeedsConfigEntry reports whether a saved config value cannot be used, so
// a person must enter the config again before the fleet can start.
func (f *Fleet) NeedsConfigEntry() bool {
	return f.configErr != nil
}

// FleetCreate is the input shape for CreateFleet. Tenant id is read
// from the request context via RLS; passing it as a parameter would let
// callers bypass the policy. The Fleet prefix disambiguates it from
// fleet.Store, which serves allocations rather than templates.
//
//nolint:revive // intentional Fleet-prefix to disambiguate from fleet.Store.
type FleetCreate struct {
	ProjectID int64
	Name      string
	Backend   string
	Config    map[string]string
	// ConnectionID is a live connection of the project whose plugin is the
	// backend; nil is the platform default.
	ConnectionID *int64
}

// FleetStore persists fleet templates. Implementations live below
// (Postgres-backed) and in tests (in-memory). Distinct from fleet.Store,
// which serves allocations.
//
//nolint:revive // intentional Fleet-prefix to disambiguate from fleet.Store.
type FleetStore interface {
	GetByID(ctx context.Context, id int64) (*Fleet, error)
	GetByName(ctx context.Context, projectID int64, name string) (*Fleet, error)
	ListForProject(ctx context.Context, projectID int64) ([]*Fleet, error)
	ListDeletedForProject(ctx context.Context, projectID int64) ([]*Fleet, error)
}

// ErrFleetNotFound is returned when a fleet id or name does not resolve to
// an active row.
var ErrFleetNotFound = errors.New("fleet: fleet template not found")

// PostgresFleetStore is the production FleetStore. It opens sealed plugin
// config values with cipher, so callers get plain values.
type PostgresFleetStore struct {
	pool   *db.Pool
	cipher *secretseal.Cipher
	// AgonesProjectIsolation (AGONES_PROJECT_ISOLATION) makes CreateFleet
	// and UpdateFleet refuse the Agones plugin config keys that the server
	// sets.
	AgonesProjectIsolation bool
	// Grants reads the fleet_connections grant in the transaction of a
	// fleet write that points to a connection. With none, such a write is
	// refused.
	Grants TxGrantReader
}

// NewPostgresFleetStore returns a FleetStore bound to the given pool. cipher
// is the credential cipher that CreateFleet and UpdateFleet seal with; nil
// reads values as they are stored.
func NewPostgresFleetStore(pool *db.Pool, cipher *secretseal.Cipher) *PostgresFleetStore {
	return &PostgresFleetStore{pool: pool, cipher: cipher}
}

// GetByID looks up a fleet by primary key. Returns ErrFleetNotFound when the
// id is unknown to the current tenant.
func (s *PostgresFleetStore) GetByID(ctx context.Context, id int64) (*Fleet, error) {
	var out *Fleet
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		row, qerr := q.GetFleetByID(ctx, id)
		if qerr != nil {
			if errors.Is(qerr, pgx.ErrNoRows) {
				return ErrFleetNotFound
			}
			return qerr
		}
		f, ferr := s.fleetModel(ctx, q, row, nil)
		if ferr != nil {
			return ferr
		}
		out = f
		return nil
	})
	return out, err
}

// GetByName resolves a project-scoped name to a fleet. Soft-deleted rows
// are excluded.
func (s *PostgresFleetStore) GetByName(ctx context.Context, projectID int64, name string) (*Fleet, error) {
	var out *Fleet
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		row, qerr := q.GetFleetByName(ctx, sqlcgen.GetFleetByNameParams{
			ProjectID: projectID,
			Name:      name,
		})
		if qerr != nil {
			if errors.Is(qerr, pgx.ErrNoRows) {
				return ErrFleetNotFound
			}
			return qerr
		}
		f, ferr := s.fleetModel(ctx, q, row, nil)
		if ferr != nil {
			return ferr
		}
		out = f
		return nil
	})
	return out, err
}

// ListForProject returns active fleet templates for a project, ordered by
// name.
func (s *PostgresFleetStore) ListForProject(ctx context.Context, projectID int64) ([]*Fleet, error) {
	var out []*Fleet
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		rows, qerr := q.ListFleetsForProject(ctx, projectID)
		if qerr != nil {
			return qerr
		}
		targets := map[int64]string{}
		for _, row := range rows {
			f, ferr := s.fleetModel(ctx, q, row, targets)
			if ferr != nil {
				return ferr
			}
			out = append(out, f)
		}
		return nil
	})
	return out, err
}

// ListDeletedForProject returns the deleted fleet templates of a project,
// newest deletion first.
func (s *PostgresFleetStore) ListDeletedForProject(ctx context.Context, projectID int64) ([]*Fleet, error) {
	var out []*Fleet
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		rows, qerr := q.ListDeletedFleetsForProject(ctx, projectID)
		if qerr != nil {
			return qerr
		}
		targets := map[int64]string{}
		for _, row := range rows {
			f, ferr := s.fleetModel(ctx, q, row, targets)
			if ferr != nil {
				return ferr
			}
			out = append(out, f)
		}
		return nil
	})
	return out, err
}

// fleetRowToModel decodes a fleet row and opens its sealed config values for
// target, the seal target of the connection of the row ("" for the platform
// default).
func fleetRowToModel(cipher *secretseal.Cipher, row sqlcgen.Fleet, target string) (*Fleet, error) {
	cfg, err := decodeFleetConfig(row.Config)
	if err != nil {
		return nil, err
	}
	f := &Fleet{
		ID:           row.ID,
		TenantID:     row.TenantID,
		ProjectID:    row.ProjectID,
		Name:         row.Name,
		Backend:      row.Backend,
		Config:       cfg,
		CreatedAt:    row.CreatedAt.Time,
		UpdatedAt:    row.UpdatedAt.Time,
		ConnectionID: row.ConnectionID,
		sealTarget:   target,
	}
	if row.DeletedAt.Valid {
		t := row.DeletedAt.Time
		f.DeletedAt = &t
	}
	if !ConfigIsSecret(row.Backend) {
		f.configErr = blankSealed(cfg)
		return f, nil
	}
	f.configErr = openConfig(cipher, row.ProjectID, row.ID, target, cfg)
	if f.configErr != nil && row.ConnectionID != nil {
		f.configErr = ErrConfigForOtherTarget
	}
	return f, nil
}

// fleetModel is fleetRowToModel with the seal target of the connection of
// row, read in the transaction of q with no lock. targets keeps the targets
// that a list has read; it may be nil.
func (s *PostgresFleetStore) fleetModel(ctx context.Context, q *sqlcgen.Queries, row sqlcgen.Fleet, targets map[int64]string) (*Fleet, error) {
	target, err := rowSealTarget(ctx, q, row, targets)
	if err != nil {
		return nil, err
	}
	return fleetRowToModel(s.cipher, row, target)
}

// rowSealTarget returns the seal target of a fleet row: "" on the platform
// default and for a config that is not sealed, else the target of its
// connection, also when the connection is deleted.
func rowSealTarget(ctx context.Context, q *sqlcgen.Queries, row sqlcgen.Fleet, targets map[int64]string) (string, error) {
	if row.ConnectionID == nil || !ConfigIsSecret(row.Backend) {
		return "", nil
	}
	id := *row.ConnectionID
	if target, ok := targets[id]; ok {
		return target, nil
	}
	c, err := q.GetFleetConnectionForStop(ctx, sqlcgen.GetFleetConnectionForStopParams{ProjectID: row.ProjectID, ID: id})
	if err != nil {
		return "", fmt.Errorf("fleet: read the connection of fleet %d: %w", row.ID, err)
	}
	target, err := connectionRowSealTarget(c)
	if err != nil {
		return "", err
	}
	if targets != nil {
		targets[id] = target
	}
	return target, nil
}

// lockedSealTarget returns the seal target of connection id of the project,
// read with a share lock for a write that seals: the settings do not change
// before the write commits. A nil id is the platform default.
func lockedSealTarget(ctx context.Context, q *sqlcgen.Queries, projectID int64, id *int64) (string, error) {
	if id == nil {
		return "", nil
	}
	c, err := q.GetFleetConnectionForShare(ctx, sqlcgen.GetFleetConnectionForShareParams{ProjectID: projectID, ID: *id})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConnectionGone
	}
	if err != nil {
		return "", err
	}
	return connectionRowSealTarget(c)
}

func connectionRowSealTarget(c sqlcgen.FleetConnection) (string, error) {
	settings, err := decodeFleetConfig(c.Settings)
	if err != nil {
		return "", fmt.Errorf("fleet: connection settings: %w", err)
	}
	return connectionSealTarget(c.ID, settings), nil
}

// connectionSealTarget names the target that the sealed config values of a
// fleet on connection id are for: the id and a SHA-256 of all its plain
// settings. Each key and value is written with its length first, so two
// different settings never give the same bytes. A change of a setting, a
// move to another connection or to the platform default, gives another
// target, and a value sealed for the old one does not open.
func connectionSealTarget(id int64, settings map[string]string) string {
	var b []byte
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		for _, part := range []string{k, settings[k]} {
			b = strconv.AppendInt(b, int64(len(part)), 10)
			b = append(b, ':')
			b = append(b, part...)
		}
	}
	sum := sha256.Sum256(b)
	return "connection:" + strconv.FormatInt(id, 10) + ":" + hex.EncodeToString(sum[:])
}

// blankSealed empties each value of an Agones config that has a sealed
// prefix, in place, and returns ErrConfigNotOpened when it found one. This
// release never seals an Agones config, so such a value was written by an
// older release or typed by a tenant. The value is not opened: the API
// returns an Agones config, so opening it would decrypt any frame that a
// caller puts in it.
func blankSealed(cfg map[string]string) error {
	var err error
	for k, v := range cfg {
		if strings.HasPrefix(v, sealedValuePrefix) || strings.HasPrefix(v, dataValuePrefix) {
			cfg[k] = ""
			err = ErrConfigNotOpened
		}
	}
	return err
}

// sealedValuePrefix marks a config value sealed under a legacy key. The
// secretseal frame is binary, so a stored value is this prefix and the
// base64 of the frame.
const sealedValuePrefix = "ggseal1:"

// dataValuePrefix marks a config value sealed under the data key, bound to
// its project, fleet and config key.
const dataValuePrefix = "ggseal2:"

const configPurpose = "fleets.config"

// configAD binds a sealed config value to its row: the project, the fleet id
// and the config key, and for a fleet on a connection the seal target of the
// connection. A value copied into another fleet, even one of the same
// project with the same key, does not open there, and a value of a fleet on a
// connection does not open after a move or a change of the connection
// settings. CreateFleet takes the id from the sequence before it seals. The
// platform default (target "") keeps the row data of earlier releases.
func configAD(projectID, fleetID int64, key, target string) []byte {
	parts := []string{strconv.FormatInt(projectID, 10), strconv.FormatInt(fleetID, 10), key}
	if target != "" {
		parts = append(parts, target)
	}
	return secretseal.RowAD(configPurpose, parts...)
}

// legacyAgonesBackend is the stored backend name of an Agones fleet before
// the rename to AgonesBackend. It is only for a row that a host of an older
// release (or manual SQL) wrote after the rename: its config is an Agones
// config, so it stays plain. The server never writes this name.
const legacyAgonesBackend = "agones"

// ConfigIsSecret reports whether the config values of a backend are sealed
// at rest and kept out of the dashboard. Only the Agones plugin config is
// known and has no secret; another plugin config is free-form. The SQL rule
// in secret_conversion_tenants and ListFleetConfigsToConvert names the same
// two backends.
func ConfigIsSecret(backend string) bool {
	return backend != AgonesBackend && backend != legacyAgonesBackend
}

// encodeFleetConfig returns the stored JSON of a config. With a cipher, each
// value of a secret config is sealed for target; keys stay plain.
func encodeFleetConfig(cipher *secretseal.Cipher, projectID, fleetID int64, target, backend string, m map[string]string) ([]byte, error) {
	if len(m) == 0 {
		return []byte("{}"), nil
	}
	if cipher != nil && ConfigIsSecret(backend) {
		sealed := make(map[string]string, len(m))
		for k, v := range m {
			stored, err := sealValue(cipher, projectID, fleetID, target, k, v)
			if err != nil {
				return nil, err
			}
			sealed[k] = stored
		}
		m = sealed
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("fleet: encode config: %w", err)
	}
	return b, nil
}

func sealValue(cipher *secretseal.Cipher, projectID, fleetID int64, target, key, value string) (string, error) {
	prefix := sealedValuePrefix
	if cipher.IsDataCipher() {
		prefix = dataValuePrefix
	}
	frame, err := cipher.SealRow([]byte(value), configAD(projectID, fleetID, key, target))
	if err != nil {
		return "", fmt.Errorf("fleet: seal config: %w", err)
	}
	return prefix + base64.StdEncoding.EncodeToString(frame), nil
}

// openConfig opens the sealed values of a plugin config in place. With a
// legacy cipher or none, a value without a prefix is plain (a row written
// before sealing, or with no cipher). With the data cipher only a value
// sealed under the data key for this project, fleet, key and target is
// valid. A value that does not open is set to empty, so its sealed text never
// reaches a caller, and ErrConfigNotOpened is returned. Only a plugin config
// is opened: an Agones plugin config is returned by the API, so opening it
// would decrypt any frame that a caller puts in it.
func openConfig(cipher *secretseal.Cipher, projectID, fleetID int64, target string, cfg map[string]string) error {
	var err error
	for k, v := range cfg {
		plain, ok, sealed := openValue(cipher, projectID, fleetID, target, k, v)
		if !sealed {
			continue
		}
		if !ok {
			err = ErrConfigNotOpened
		}
		cfg[k] = plain
	}
	return err
}

// openValue opens one stored value. sealed is false for a plain value that
// the cipher accepts as plain.
func openValue(cipher *secretseal.Cipher, projectID, fleetID int64, target, key, value string) (plain string, ok, sealed bool) {
	if encoded, found := strings.CutPrefix(value, dataValuePrefix); found {
		if !cipher.IsDataCipher() {
			return "", false, true
		}
		plain, err := openSealed(cipher, encoded, configAD(projectID, fleetID, key, target))
		return plain, err == nil, true
	}
	if cipher.IsDataCipher() {
		return "", false, true
	}
	if encoded, found := strings.CutPrefix(value, sealedValuePrefix); found {
		plain, err := openSealed(cipher, encoded, nil)
		return plain, err == nil, true
	}
	return value, true, false
}

// openSealed opens the base64 frame of a sealed value. The error has no
// part of the value.
func openSealed(cipher *secretseal.Cipher, encoded string, ad []byte) (string, error) {
	if cipher == nil {
		return "", errors.New("no key to open it")
	}
	frame, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	plain, err := cipher.OpenRow(frame, ad)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// ConvertConfig returns a stored config in the format of the data key.
// changed is false when it already is, and for an Agones plugin config, which
// stays plain. A value sealed under a legacy key must open with legacy; a value
// with no prefix is plain. A value that does not open is an error and is
// never taken as plain. It uses the row data of the platform default: rows
// of earlier releases have no connection, and this release writes each value
// of a fleet on a connection in the data format, which the conversion does
// not list. A value that it seals for a fleet on a connection does not open
// there, so the fleet refuses to start until the config is entered again.
func ConvertConfig(legacy, data *secretseal.Cipher, projectID, fleetID int64, backend string, raw []byte) (converted []byte, changed bool, err error) {
	if !ConfigIsSecret(backend) {
		return raw, false, nil
	}
	cfg, err := decodeFleetConfig(raw)
	if err != nil {
		return nil, false, err
	}
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		next, moved, err := convertValue(legacy, data, projectID, fleetID, k, v)
		if err != nil {
			return nil, false, err
		}
		out[k] = next
		changed = changed || moved
	}
	if !changed {
		return raw, false, nil
	}
	converted, err = json.Marshal(out)
	if err != nil {
		return nil, false, fmt.Errorf("fleet: encode config: %w", err)
	}
	return converted, true, nil
}

// The causes of a config value that does not convert. A tenant types the
// config keys and can type a value with a sealed prefix, so a cause names
// only its class: no key, no offset and no byte of the value.
var (
	errValueNotBase64 = errors.New("the value is not base64")
	errValueNotFrame  = errors.New("the value is not a sealed frame")
	errValueNoKey     = errors.New("no key to open it")
)

func convertValue(legacy, data *secretseal.Cipher, projectID, fleetID int64, key, value string) (string, bool, error) {
	if encoded, found := strings.CutPrefix(value, dataValuePrefix); found {
		if _, err := openToConvert(data, encoded, configAD(projectID, fleetID, key, ""), secretseal.IsDataFrame); err != nil {
			return "", false, fmt.Errorf("fleet config: the data key does not open a value: %w", err)
		}
		return value, false, nil
	}
	plain := value
	if encoded, found := strings.CutPrefix(value, sealedValuePrefix); found {
		var err error
		if plain, err = openToConvert(legacy, encoded, nil, secretseal.IsLegacyFrame); err != nil {
			return "", false, fmt.Errorf("fleet config: no legacy key opens a value: %w", err)
		}
		if isOwnDataValue(data, projectID, fleetID, key, plain) {
			return plain, true, nil
		}
	}
	stored, err := sealValue(data, projectID, fleetID, "", key, plain)
	if err != nil {
		return "", false, err
	}
	return stored, true, nil
}

// isOwnDataValue reports whether text, opened from a legacy value, is a value
// in the data format that opens under the row data of this project, fleet and
// key. A host of the previous release reads such a value as plain text and
// seals it again under the legacy key when a fleet is renamed or edited. The
// conversion then keeps the inner value as it is. Text that does not open
// under this row data, for example the value of another fleet of the project,
// is sealed as text, and no other row data is tried, so a value never moves to
// another row or key.
func isOwnDataValue(data *secretseal.Cipher, projectID, fleetID int64, key, text string) bool {
	encoded, found := strings.CutPrefix(text, dataValuePrefix)
	if !found {
		return false
	}
	_, err := openToConvert(data, encoded, configAD(projectID, fleetID, key, ""), secretseal.IsDataFrame)
	return err == nil
}

// openToConvert opens the base64 frame of a sealed value for the conversion.
// isFrame checks the version byte first, so an open error is one of the
// fixed texts of the cipher (a short frame or a failed authentication).
func openToConvert(cipher *secretseal.Cipher, encoded string, ad []byte, isFrame func([]byte) bool) (string, error) {
	if cipher == nil {
		return "", errValueNoKey
	}
	frame, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", errValueNotBase64
	}
	if !isFrame(frame) {
		return "", errValueNotFrame
	}
	plain, err := cipher.OpenRow(frame, ad)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func decodeFleetConfig(b []byte) (map[string]string, error) {
	if len(b) == 0 {
		return map[string]string{}, nil
	}
	var out map[string]string
	if err := json.Unmarshal(b, &out); err != nil {
		// The texts of the JSON errors name a character of the input or a
		// config key, which a tenant types: keep only the class.
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.As(err, &typeErr) && typeErr.Field != "":
			return nil, errors.New("fleet: decode config: a value is not a string")
		case errors.As(err, &typeErr):
			return nil, errors.New("fleet: decode config: not a JSON object")
		default:
			return nil, errors.New("fleet: decode config: not valid JSON")
		}
	}
	if out == nil {
		out = map[string]string{}
	}
	return out, nil
}
