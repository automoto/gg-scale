package fleet

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/webutil"
)

// Limits on a fleet config, for the dashboard form and the management API.
const (
	MaxConfigKeys     = 64
	MaxConfigKeyOrVal = 256
)

// Audit actions of the fleet writes. The dashboard and tokens use the same
// names, with different actors.
const (
	actionCreate  = "fleet.template.create"
	actionUpdate  = "fleet.template.update"
	actionDelete  = "fleet.template.delete"
	actionRestore = "fleet.template.restore"

	actionAllocate   = "fleet.allocate.manual"
	actionDeallocate = "fleet.deallocate.manual"
)

var (
	// errNoFleetStore means the manager has no Postgres fleet store, so the
	// fleet writes cannot run.
	errNoFleetStore = errors.New("fleet: no fleet store for writes")
	// ErrFleetNameTaken means a live fleet of the project has the name.
	ErrFleetNameTaken = errors.New("fleet: a fleet with that name already exists in this Game Project")
)

// InvalidError means the name or config is not valid. The text names the
// field and never the value, because a plugin config can hold a secret. The
// dashboard and the management API show it as it is.
type InvalidError string

func (e InvalidError) Error() string { return string(e) }

// ErrConfigNotOpened means a sealed value of a plugin config does not open
// with the credential key (the key was lost or changed). The value is not
// used: a write that keeps it, an allocation, and a plugin cleanup are
// refused until the config is entered again.
const ErrConfigNotOpened = InvalidError("A saved plugin config value cannot be opened. Enter the plugin config again.")

// ErrConfigForOtherTarget means a sealed value of the config of a fleet on a
// connection does not open for that connection and its settings now. Each
// sealed value is for one target, so after a move of the fleet or a change
// of the connection settings a person must enter it again. The key can also
// be lost or changed: the cipher cannot tell the two apart.
const ErrConfigForOtherTarget = InvalidError("The saved secret config values of this fleet were entered for another backend target, or the settings of its connection changed. Enter the plugin config again.")

// RetypeSealedError refuses a move of a fleet to another backend target
// that keeps a saved secret config value. It names the keys, never a value.
func RetypeSealedError(keys []string) InvalidError {
	return InvalidError("The fleet moves to another backend target, so its secret config values must be entered again. Enter a new value for each of these keys, or remove the key: " + strings.Join(slices.Sorted(slices.Values(keys)), ", ") + ".")
}

// ErrLegacyAgonesBackend refuses a config edit of a fleet stored with the
// backend name of an earlier release ("agones"). The form and the checks of
// such a row do not match its Agones config, so an edit could erase it. In
// the store, a rename without a config and a delete still work. The control
// panel and the management API refuse each write of such a row before the
// store, because the old name has no feature grant.
const ErrLegacyAgonesBackend = InvalidError("This fleet has the backend name of an earlier release (agones), so its config cannot be changed. An operator must rename the backend to plugin:agones first.")

// ValidateConfig checks a fleet config. Its messages never carry a value.
// An Agones plugin config needs fleet_name and may have namespace and
// selector.* keys: at most MaxConfigKeys selector keys, not counting the two
// fixed keys.
// A plugin config is free-form, with at most MaxConfigKeys keys. A key
// (without the selector prefix) or value is at most MaxConfigKeyOrVal bytes.
func ValidateConfig(backend string, cfg map[string]string) error {
	agones := backend == AgonesBackend
	keys := 0
	for k, v := range cfg {
		name, fixed := k, false
		if agones {
			switch {
			case k == "fleet_name" || k == "namespace":
				fixed = true
			case strings.HasPrefix(k, selectorPrefix):
				name = strings.TrimPrefix(k, selectorPrefix)
				keys++
			default:
				return InvalidError("Unknown agones config key.")
			}
		} else {
			keys++
		}
		if !webutil.ValidText(k) || !webutil.ValidText(v) || strings.ContainsFunc(k, invisibleRune) {
			return InvalidError("A config key or value is not valid text.")
		}
		if len(v) > MaxConfigKeyOrVal || len(name) > MaxConfigKeyOrVal || (!fixed && name == "") {
			return InvalidError("A config key or value is empty or too long.")
		}
	}
	if keys > MaxConfigKeys {
		return InvalidError("Too many config keys.")
	}
	if agones && strings.TrimSpace(cfg["fleet_name"]) == "" {
		return InvalidError("Fleet name is required.")
	}
	return nil
}

const selectorPrefix = "selector."

// ErrAgonesServerSetKey refuses an agones config key that the server sets
// when Agones project isolation is on.
const ErrAgonesServerSetKey = InvalidError("Agones project isolation is on: the server sets the namespace and the ggscale.dev/ selector labels. Remove the namespace key and each selector.ggscale.dev/ key.")

// AgonesServerSetKey reports whether key is an agones config key that only
// the server sets when Agones project isolation is on: namespace, and each
// selector key with the ggscale.dev/ prefix. Spaces around the key and the
// label name do not change the result.
func AgonesServerSetKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "namespace" {
		return true
	}
	label, ok := strings.CutPrefix(key, selectorPrefix)
	return ok && strings.HasPrefix(strings.TrimSpace(label), "ggscale.dev/")
}

// invisibleRune reports a control or format character (zero-width space,
// word joiner, byte order mark), which a config key must not hold.
func invisibleRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

// ErrConnectionConfigKey refuses a config key of a fleet on a project
// connection that is not printable ASCII.
const ErrConnectionConfigKey = InvalidError("A config key of a fleet on a project connection must hold only printable ASCII characters.")

// checkConnectionConfig checks the config of a fleet on a project
// connection: each key is printable ASCII, so no look-alike or invisible
// character hides a key from the check, and no key is one that the server
// sets (compared without case, as a plugin may ignore case).
func checkConnectionConfig(cfg map[string]string) error {
	for k := range cfg {
		if strings.ContainsFunc(k, func(r rune) bool { return r > unicode.MaxASCII || !unicode.IsPrint(r) }) {
			return ErrConnectionConfigKey
		}
		if AgonesServerSetKey(k) {
			return ErrServerSetKeyOnConnection
		}
	}
	return nil
}

// checkServerSetKeys refuses the keys of AgonesServerSetKey in an agones
// config when Agones project isolation is on.
func (s *PostgresFleetStore) checkServerSetKeys(backend string, cfg map[string]string) error {
	if !s.AgonesProjectIsolation || backend != AgonesBackend {
		return nil
	}
	for k := range cfg {
		if AgonesServerSetKey(k) {
			return ErrAgonesServerSetKey
		}
	}
	return nil
}

func validateName(name string) error {
	if strings.TrimSpace(name) == "" {
		return InvalidError("Name is required.")
	}
	if !ValidText(name) {
		return InvalidError("Name is not valid or too long.")
	}
	return nil
}

// AgonesBackend is the backend name of the Agones plugin
// (ggscale-fleet-agones). Its config has known keys and no secret.
const AgonesBackend = "plugin:agones"

// PluginNamePattern is the set of plugin names: lowercase letters, digits,
// "_" and "-", at most 64 characters, starting with a letter or digit. It
// matches the plugin binary name ggscale-fleet-<name> in FLEET_PLUGIN_DIR.
var PluginNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// validateBackend accepts the bare name plugin (kept for older fleets) and
// plugin:<name> with a name that PluginNamePattern allows, for example
// plugin:agones.
func validateBackend(backend string) error {
	if backend == "plugin" {
		return nil
	}
	if name, ok := strings.CutPrefix(backend, "plugin:"); ok && PluginNamePattern.MatchString(name) {
		return nil
	}
	return InvalidError("Backend must be plugin:<name>, for example " + AgonesBackend + " (name: lowercase letters, digits, _ and -, at most 64 characters).")
}

// BackendMatches reports whether a fleet stored with backend stored can run on
// a manager whose backend is named running. A stored bare "plugin" matches any
// "plugin:<name>" manager except the Agones plugin: an Agones fleet is always
// stored as AgonesBackend, with a config of known keys.
func BackendMatches(stored, running string) bool {
	if stored == running {
		return true
	}
	return stored == "plugin" && strings.HasPrefix(running, "plugin:") && running != AgonesBackend
}

func translateName(err error) error {
	if webutil.IsUniqueViolation(err) {
		return ErrFleetNameTaken
	}
	return err
}

// configKeys returns the sorted keys. It is never nil, so the audit row has
// [] and not null for no config.
func configKeys(cfg map[string]string) []string {
	keys := slices.AppendSeq(make([]string, 0, len(cfg)), maps.Keys(cfg))
	slices.Sort(keys)
	return keys
}

// CreateFleet inserts a fleet and its audit row in one transaction. It does
// no authorization. The values of a plugin config are sealed with the
// cipher of the store for the id of the new row; with a nil cipher they are
// stored plain. The audit payload has config keys, never values.
func (s *PostgresFleetStore) CreateFleet(ctx context.Context, tenantID int64, in FleetCreate, actor projectadmin.Actor) (*Fleet, error) {
	if s == nil {
		return nil, errNoFleetStore
	}
	if err := validateName(in.Name); err != nil {
		return nil, err
	}
	if err := validateBackend(in.Backend); err != nil {
		return nil, err
	}
	if err := ValidateConfig(in.Backend, in.Config); err != nil {
		return nil, err
	}
	if err := s.checkServerSetKeys(in.Backend, in.Config); err != nil {
		return nil, err
	}
	var out *Fleet
	err := s.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		// The values are sealed for the id of the row, so the id is taken
		// before the insert. The insert is in the same transaction: no row
		// is stored with a value sealed for another id.
		live, err := q.IsLiveProjectOfTenant(ctx, in.ProjectID)
		if err != nil {
			return err
		}
		if !live {
			return ErrProjectNotFound
		}
		target := ""
		if in.ConnectionID != nil {
			var err error
			if target, err = s.checkConnectionTarget(ctx, tx, tenantID, in.ProjectID, *in.ConnectionID, in.Backend, in.Config); err != nil {
				return err
			}
		}
		id, qerr := q.NextFleetID(ctx)
		if qerr != nil {
			return qerr
		}
		cfg, qerr := encodeFleetConfig(s.cipher, in.ProjectID, id, target, in.Backend, in.Config)
		if qerr != nil {
			return qerr
		}
		row, qerr := q.CreateFleet(ctx, sqlcgen.CreateFleetParams{
			ID: id, ProjectID: in.ProjectID, Name: in.Name, Backend: in.Backend, Config: cfg, ConnectionID: in.ConnectionID,
		})
		if qerr != nil {
			return translateName(qerr)
		}
		f, ferr := fleetRowToModel(s.cipher, row, target)
		if ferr != nil {
			return ferr
		}
		out = f
		return actor.Audit(ctx, tx, tenantID, in.ProjectID, actionCreate, strconv.FormatInt(f.ID, 10), map[string]any{
			"fleet_name": f.Name, "backend": f.Backend, "config_keys": configKeys(in.Config), "connection_id": in.ConnectionID,
		})
	})
	if err != nil {
		return nil, fmt.Errorf("fleet: create fleet: %w", err)
	}
	return out, nil
}

// UpdateFleet changes the name and config of a live fleet of the project. A
// nil name or config keeps the stored value. The config is written again on
// every update, so the values of a plugin config are sealed. The
// backend is fixed. It returns ErrFleetNotFound for a deleted fleet or a
// fleet of another project.
func (s *PostgresFleetStore) UpdateFleet(ctx context.Context, tenantID, projectID, id int64, name *string, config map[string]string, actor projectadmin.Actor) (*Fleet, error) {
	return s.UpdateFleetKeeping(ctx, tenantID, projectID, id, name, config, nil, actor)
}

// UpdateFleetKeeping is UpdateFleet for a form that does not show the saved
// values: each key of keep that has an empty value in config keeps its saved
// value. The saved value is opened in the transaction of the write, for the
// target that the write seals for, so a value never moves to a target that
// changed after the form was read.
func (s *PostgresFleetStore) UpdateFleetKeeping(ctx context.Context, tenantID, projectID, id int64, name *string, config map[string]string, keep []string, actor projectadmin.Actor) (*Fleet, error) {
	if s == nil {
		return nil, errNoFleetStore
	}
	if name != nil {
		if err := validateName(*name); err != nil {
			return nil, err
		}
	}
	var out *Fleet
	err := s.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		var err error
		out, err = s.updateFleetTx(ctx, tx, tenantID, projectID, id, name, config, keep, actor)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("fleet: update fleet: %w", err)
	}
	return out, nil
}

// UpdateFleetWithConnection is UpdateFleet and a move to connectionID (nil:
// the platform default) in one transaction: a refused move or change writes
// nothing. The move runs first and checks the new config when one is given,
// and the change then checks the config against the new connection, so each
// check sees the state after the call. A move to another target needs a new
// config when the fleet has saved secret values (see setFleetConnectionTx).
func (s *PostgresFleetStore) UpdateFleetWithConnection(ctx context.Context, tenantID, projectID, id int64, name *string, config map[string]string, connectionID *int64, actor projectadmin.Actor) (*Fleet, error) {
	if s == nil {
		return nil, errNoFleetStore
	}
	if name != nil {
		if err := validateName(*name); err != nil {
			return nil, err
		}
	}
	var out *Fleet
	err := s.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		if _, err := s.setFleetConnectionTx(ctx, tx, tenantID, projectID, id, connectionID, config, actor); err != nil {
			return err
		}
		var err error
		out, err = s.updateFleetTx(ctx, tx, tenantID, projectID, id, name, config, nil, actor)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("fleet: update fleet with connection: %w", err)
	}
	return out, nil
}

// updateFleetTx is the write of UpdateFleetKeeping in tx. The settings of the
// connection of the fleet are read with a share lock: the saved values are
// opened, and the new values sealed, for the same target, and the target
// does not change before the commit.
func (s *PostgresFleetStore) updateFleetTx(ctx context.Context, tx pgx.Tx, tenantID, projectID, id int64, name *string, config map[string]string, keep []string, actor projectadmin.Actor) (*Fleet, error) {
	q := sqlcgen.New(tx)
	cur, err := q.GetProjectFleet(ctx, sqlcgen.GetProjectFleetParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur.DeletedAt.Valid) {
		return nil, ErrFleetNotFound
	}
	if err != nil {
		return nil, err
	}
	target := ""
	if ConfigIsSecret(cur.Backend) {
		if target, err = lockedSealTarget(ctx, q, projectID, cur.ConnectionID); err != nil {
			return nil, err
		}
	}
	newName := cur.Name
	if name != nil {
		newName = *name
	}
	if config != nil && cur.Backend == legacyAgonesBackend {
		return nil, ErrLegacyAgonesBackend
	}
	if err := s.keepStoredValues(ctx, cur, target, config, keep); err != nil {
		return nil, err
	}
	if config != nil {
		if err := ValidateConfig(cur.Backend, config); err != nil {
			return nil, err
		}
		if err := s.checkServerSetKeys(cur.Backend, config); err != nil {
			return nil, err
		}
		if cur.ConnectionID != nil {
			if err := checkConnectionConfig(config); err != nil {
				return nil, err
			}
		}
	}
	if config == nil {
		// Write the stored config again, so a row stored before sealing is
		// sealed now. A value that does not open is never sealed again.
		stored, err := fleetRowToModel(s.cipher, cur, target)
		if err != nil {
			return nil, err
		}
		if config, err = stored.OpenedConfig(ctx); err != nil {
			return nil, err
		}
	}
	newCfg, err := encodeFleetConfig(s.cipher, cur.ProjectID, cur.ID, target, cur.Backend, config)
	if err != nil {
		return nil, err
	}
	row, err := q.UpdateProjectFleet(ctx, sqlcgen.UpdateProjectFleetParams{ProjectID: projectID, ID: id, Name: newName, Config: newCfg})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrFleetNotFound
	}
	if err != nil {
		return nil, translateName(err)
	}
	f, err := fleetRowToModel(s.cipher, row, target)
	if err != nil {
		return nil, err
	}
	return f, actor.Audit(ctx, tx, tenantID, projectID, actionUpdate, strconv.FormatInt(id, 10), map[string]any{
		"fleet_name": f.Name, "backend": f.Backend, "config_keys": configKeys(f.Config),
	})
}

// keepStoredValues gives each key of keep that has an empty value in config
// its saved value, opened for target. It opens nothing when no key needs it.
func (s *PostgresFleetStore) keepStoredValues(ctx context.Context, cur sqlcgen.Fleet, target string, config map[string]string, keep []string) error {
	var stored map[string]string
	for _, k := range keep {
		if v, ok := config[k]; !ok || v != "" {
			continue
		}
		if stored == nil {
			f, err := fleetRowToModel(s.cipher, cur, target)
			if err != nil {
				return err
			}
			if stored, err = f.OpenedConfig(ctx); err != nil {
				return err
			}
		}
		if v, ok := stored[k]; ok {
			config[k] = v
		}
	}
	return nil
}

// DeleteFleet soft-deletes a live fleet of the project. Live allocations do
// not stop the delete. It returns ErrFleetNotFound when no live fleet matched.
func (s *PostgresFleetStore) DeleteFleet(ctx context.Context, tenantID, projectID, id int64, actor projectadmin.Actor) error {
	if s == nil {
		return errNoFleetStore
	}
	err := s.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		row, err := sqlcgen.New(tx).SoftDeleteProjectFleet(ctx, sqlcgen.SoftDeleteProjectFleetParams{ProjectID: projectID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFleetNotFound
		}
		if err != nil {
			return err
		}
		return actor.Audit(ctx, tx, tenantID, projectID, actionDelete, strconv.FormatInt(id, 10), map[string]any{
			"fleet_name": row.Name, "backend": row.Backend,
		})
	})
	if err != nil {
		return fmt.Errorf("fleet: delete fleet: %w", err)
	}
	return nil
}

// RestoreFleet undoes a delete: same id, name, backend, and config. It
// returns ErrFleetNotFound when no deleted fleet of the project matched, and
// ErrFleetNameTaken when a live fleet has the name now.
func (s *PostgresFleetStore) RestoreFleet(ctx context.Context, tenantID, projectID, id int64, actor projectadmin.Actor) (*Fleet, error) {
	if s == nil {
		return nil, errNoFleetStore
	}
	var out *Fleet
	err := s.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		row, err := q.RestoreProjectFleet(ctx, sqlcgen.RestoreProjectFleetParams{ProjectID: projectID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFleetNotFound
		}
		if err != nil {
			return translateName(err)
		}
		// A fleet on a deleted connection stays deleted: it could not start.
		target, err := lockedSealTarget(ctx, q, projectID, row.ConnectionID)
		if err != nil {
			return err
		}
		f, ferr := fleetRowToModel(s.cipher, row, target)
		if ferr != nil {
			return ferr
		}
		out = f
		return actor.Audit(ctx, tx, tenantID, projectID, actionRestore, strconv.FormatInt(id, 10), map[string]any{
			"fleet_name": f.Name, "backend": f.Backend,
		})
	})
	if err != nil {
		return nil, fmt.Errorf("fleet: restore fleet: %w", err)
	}
	return out, nil
}

// setFleetConnectionTx moves a live fleet of the project to a connection, or
// to the platform default with a nil connectionID, in tx. The backend stays,
// so a fleet moves between the platform default and connections of its
// plugin. A server that runs stays on the connection of its row. The move
// takes no project lock: it reads the target connection with a share lock,
// which waits for a delete in progress and then sees the delete. The target
// is checked with cfg, or with the stored config when cfg is nil. A sealed
// value is for one target, so a move to another target (including to or from
// the platform default) with no cfg is refused when the fleet has saved
// secret values: each must be entered again.
func (s *PostgresFleetStore) setFleetConnectionTx(ctx context.Context, tx pgx.Tx, tenantID, projectID, id int64, connectionID *int64, cfg map[string]string, actor projectadmin.Actor) (*Fleet, error) {
	q := sqlcgen.New(tx)
	cur, err := q.GetProjectFleet(ctx, sqlcgen.GetProjectFleetParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur.DeletedAt.Valid) {
		return nil, ErrFleetNotFound
	}
	if err != nil {
		return nil, err
	}
	stored, err := decodeFleetConfig(cur.Config)
	if err != nil {
		return nil, err
	}
	moves := !slices.Equal(optional(cur.ConnectionID), optional(connectionID))
	if moves && cfg == nil && ConfigIsSecret(cur.Backend) && len(stored) > 0 {
		return nil, RetypeSealedError(configKeys(stored))
	}
	target := ""
	if connectionID != nil {
		if cfg == nil {
			cfg = stored
		}
		if target, err = s.checkConnectionTarget(ctx, tx, tenantID, projectID, *connectionID, cur.Backend, cfg); err != nil {
			return nil, err
		}
	}
	row, err := q.SetProjectFleetConnection(ctx, sqlcgen.SetProjectFleetConnectionParams{ProjectID: projectID, ID: id, ConnectionID: connectionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrFleetNotFound
	}
	if err != nil {
		return nil, err
	}
	f, err := fleetRowToModel(s.cipher, row, target)
	if err != nil {
		return nil, err
	}
	return f, actor.Audit(ctx, tx, tenantID, projectID, actionUpdate, strconv.FormatInt(id, 10), map[string]any{
		"fleet_name": f.Name, "backend": f.Backend, "connection_id": connectionID,
	})
}

// checkConnectionTarget checks, in the transaction of a fleet write, that a
// fleet of backend with cfg can point to the connection: cfg sets no key
// that the server sets, the fleet_connections grant is on (no cache), the
// connection is live and of the project (read with a share lock, so a
// delete in progress is waited for), and its plugin is the backend. It
// returns the seal target of the connection; the share lock keeps it until
// the commit.
func (s *PostgresFleetStore) checkConnectionTarget(ctx context.Context, tx pgx.Tx, tenantID, projectID, connectionID int64, backend string, cfg map[string]string) (string, error) {
	if err := checkConnectionConfig(cfg); err != nil {
		return "", err
	}
	if s.Grants == nil {
		return "", fmt.Errorf("%w: no grant reader", ErrFeatureRevoked)
	}
	granted, err := s.Grants.FeatureGrantedTx(ctx, tx, tenantID, projectID, rbac.FeatureFleetConnections)
	if err != nil {
		return "", err
	}
	if !granted {
		return "", fmt.Errorf("%w: %s", ErrFeatureRevoked, rbac.FeatureFleetConnections)
	}
	c, err := sqlcgen.New(tx).GetFleetConnectionForShare(ctx, sqlcgen.GetFleetConnectionForShareParams{ProjectID: projectID, ID: connectionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConnectionGone
	}
	if err != nil {
		return "", err
	}
	if "plugin:"+c.Plugin != backend {
		return "", fmt.Errorf("%w: the connection is of another plugin", ErrFleetBackendMismatch)
	}
	return connectionRowSealTarget(c)
}

// ErrLiveAllocationLimit means the project already has the largest number
// of live allocations that the server allows.
var ErrLiveAllocationLimit = errors.New("this Game Project has the most live allocations that this server allows (FLEET_MAX_LIVE_ALLOCATIONS_PER_PROJECT); deallocate a server first, or ask a platform operator to release a server that this server cannot stop")

// ServerAllocate is the input of AllocateServer. The fleet is a live fleet
// of the project. A Capacity of 0 means 1.
type ServerAllocate struct {
	Fleet    *Fleet
	Region   string
	GameMode string
	Capacity int
}

// ValidText reports whether s is a valid name, backend, region, or game
// mode: valid UTF-8 with no NUL byte, at most MaxConfigKeyOrVal bytes.
func ValidText(s string) bool {
	return len(s) <= MaxConfigKeyOrVal && webutil.ValidText(s)
}

// validateAllocate checks the client input of AllocateServer. The messages
// name the field and never carry the value.
func validateAllocate(in ServerAllocate, maxCapacity int) error {
	switch {
	case !ValidText(in.Region):
		return InvalidError("Region is not valid or too long.")
	case !ValidText(in.GameMode):
		return InvalidError("Game mode is not valid or too long.")
	case in.Capacity < 0:
		return InvalidError("Capacity must be at least 1.")
	case maxCapacity > 0 && in.Capacity > maxCapacity:
		return InvalidError("Capacity is above the limit of this server.")
	}
	return nil
}

// AllocateServer starts a game server through the manager, with no
// authorization. The audit row is written in the transaction that marks the
// allocation ready: it commits with that change, and a failed audit write
// frees the server again. A failed backend call leaves no audit row.
func AllocateServer(ctx context.Context, m *Manager, tenantID int64, in ServerAllocate, actor projectadmin.Actor) (*Allocation, error) {
	if err := validateAllocate(in, m.opts.MaxCapacity); err != nil {
		return nil, err
	}
	if in.Capacity == 0 {
		in.Capacity = 1
	}
	ctx = db.WithTenant(ctx, tenantID)
	ctx = WithCommitHook(ctx, func(ctx context.Context, tx pgx.Tx, id AllocationID) error {
		return actor.Audit(ctx, tx, tenantID, in.Fleet.ProjectID, actionAllocate, strconv.FormatInt(int64(id), 10), map[string]any{
			"fleet_id":   in.Fleet.ID,
			"fleet_name": in.Fleet.Name,
			"region":     in.Region,
			"game_mode":  in.GameMode,
			"capacity":   in.Capacity,
		})
	})
	return m.Allocate(ctx, AllocationRequest{
		TenantID:  tenantID,
		ProjectID: in.Fleet.ProjectID,
		FleetID:   in.Fleet.ID,
		Region:    in.Region,
		GameMode:  in.GameMode,
		Capacity:  in.Capacity,
	})
}

// DeallocateServer stops the game server of an allocation of the project,
// with no authorization, and returns the allocation after the change. It
// returns ErrNotFound for an allocation of another project. The backend
// stops the server first; then the row is released and its audit row is
// written in one transaction, so a failed backend call changes nothing and
// can be retried. An allocation that is already released or failed is
// returned as it is, with no new audit row.
func DeallocateServer(ctx context.Context, m *Manager, tenantID, projectID int64, id AllocationID, actor projectadmin.Actor) (*Allocation, error) {
	ctx = db.WithTenant(ctx, tenantID)
	a, err := m.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if a.ProjectID != projectID {
		return nil, ErrNotFound
	}
	// The read above checked the caller. The release must follow the stop of
	// the server, also when the session of the caller ends in between.
	ctx = db.WithoutTxCheck(ctx)
	hooked := WithCommitHook(ctx, func(ctx context.Context, tx pgx.Tx, id AllocationID) error {
		return actor.Audit(ctx, tx, tenantID, projectID, actionDeallocate, strconv.FormatInt(int64(id), 10), nil)
	})
	if err := m.Deallocate(hooked, id); err != nil {
		return nil, err
	}
	return m.Get(ctx, id)
}
