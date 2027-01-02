package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/netguard"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
)

// Audit actions of the connection writes. The payload has field keys, never
// a value.
const (
	actionConnectionCreate = "fleet_connection.create"
	actionConnectionUpdate = "fleet_connection.update"
	actionConnectionDelete = "fleet_connection.delete"
)

// maxConnectionName is the longest connection name, as the table allows.
const maxConnectionName = 64

// The errors of the connection writes. Each text is fixed.
var (
	// ErrConnectionInUse means a server of the connection can still run: a
	// row that is not released, a failed row that may run included.
	ErrConnectionInUse = errors.New("fleet: a game server of the connection can still run; stop it first")
	// ErrConnectionHasFleets means a live fleet uses the connection.
	ErrConnectionHasFleets = errors.New("fleet: a fleet uses the connection; move or delete the fleet first")
	// ErrConnectionLimit means the project has the most live connections
	// that the server allows (FLEET_MAX_CONNECTIONS_PER_PROJECT).
	ErrConnectionLimit = errors.New("fleet: this Game Project has the most backend connections that this server allows")
	// ErrConnectionTestFailed means the test of the values did not pass, so
	// they are not saved. The TestResult says what failed.
	ErrConnectionTestFailed = errors.New("fleet: the connection test did not pass, so nothing was saved")
	// ErrConnectionTestLimit means the project ran the most connection
	// tests that this host allows in one minute
	// (FLEET_CONNECTION_TESTS_PER_MINUTE).
	ErrConnectionTestLimit = errors.New("fleet: too many connection tests; wait a minute")
	// ErrConnectionStale means the version of the change is not the stored
	// version: another write changed the connection after the caller read
	// it, also while the change ran its test. It is an ErrConnectionChanged,
	// which alone means a change of the connection during a start.
	ErrConnectionStale = fmt.Errorf("fleet: the connection changed after it was read; read it again: %w", ErrConnectionChanged)
	// ErrConnectionNameInvalid means the name is empty, too long or not
	// valid text.
	ErrConnectionNameInvalid = ConnectionFieldError("The connection name is required, at most 64 characters of text.")
	// ErrConnectionNameTaken means another live connection of the project has
	// the name.
	ErrConnectionNameTaken = ConnectionFieldError("Another connection of this project has this name.")
)

const (
	// connectionNameIndex is the unique index of the live names of a project.
	connectionNameIndex = "fleet_connections_project_name_live_uidx"
	// uniqueViolation is the SQLSTATE of a unique index refusal.
	uniqueViolation = "23505"
)

// connectionNameError gives ErrConnectionNameTaken for a unique violation of
// the name index: a write that ran at the same time took the name after the
// check. Another error is returned as it is.
func connectionNameError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == connectionNameIndex {
		return ErrConnectionNameTaken
	}
	return err
}

// checkNameFree refuses a name that another live connection of the project
// has. except is the id of the connection that is changed, or 0.
func (a *ConnectionAdmin) checkNameFree(ctx context.Context, tenantID, projectID, except int64, name string) error {
	return a.store.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		taken, err := sqlcgen.New(tx).FleetConnectionNameTaken(ctx, sqlcgen.FleetConnectionNameTakenParams{
			ProjectID: projectID, Name: name, ExceptID: except,
		})
		if err != nil {
			return err
		}
		if taken {
			return ErrConnectionNameTaken
		}
		return nil
	})
}

// Passed reports whether a test result lets the values be saved: the
// backend answered, took the credentials, and has every permission.
func (r TestResult) Passed() bool {
	return r.Reachable && r.CredentialsOK && len(r.MissingPermissions) == 0
}

// ConnectionAdminOptions are the settings of the connection writes.
type ConnectionAdminOptions struct {
	// Plugins are the project plugins of this server
	// (FLEET_PROJECT_PLUGINS), by backend name ("plugin:<name>"). Only a
	// plugin that serves connections can get one.
	Plugins map[string]Backend
	// Grants reads the fleet_connections grant in the transaction of a
	// create or a change. With none, each create and change is refused.
	Grants TxGrantReader
	// MaxPerProject is FLEET_MAX_CONNECTIONS_PER_PROJECT. Zero means no
	// limit.
	MaxPerProject int
	// TestTimeout limits one test (FLEET_CONNECTION_TEST_TIMEOUT). Zero
	// means no limit.
	TestTimeout time.Duration
	// TestsPerMinute is FLEET_CONNECTION_TESTS_PER_MINUTE for each project
	// on this host. Zero means no limit.
	TestsPerMinute int
	// Policy is the address rule of a URL field
	// (FLEET_CONNECTION_ALLOWED_CIDRS).
	Policy netguard.Policy
	// Resolver resolves the host name of a URL field. nil is the default
	// resolver.
	Resolver netguard.Resolver
	// Now is the clock of the test limit. nil is time.Now.
	Now func() time.Time
}

// ResultWriteTimeout limits each write of a result of the fleet cleanup job
// after a plugin call (a failed stop, the health, the turn of the
// connection). These writes also run when the part of the run has just
// ended.
const ResultWriteTimeout = 2 * time.Second

// connectionForgetTimeout limits the call that drops the client of the
// plugin after a change or a delete.
const connectionForgetTimeout = 5 * time.Second

// ConnectionAdmin creates, changes, tests and deletes the fleet connections
// of projects. It does no Casbin check: the caller checks the
// fleet_connection permission of the project first. It reads the
// fleet_connections grant again, with no cache, in the transaction of a
// create or a change. No network call runs under the project lock.
type ConnectionAdmin struct {
	store *ConnectionStore
	opts  ConnectionAdminOptions
	tests *testLimiter
	// limiter holds the test and forget calls of each connection. NewManager
	// sets the limiter of the manager here
	// (FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT); an admin with no manager has no
	// limit.
	limiter *connLimiter
}

// NewConnectionAdmin returns the connection writes of store.
func NewConnectionAdmin(store *ConnectionStore, opts ConnectionAdminOptions) *ConnectionAdmin {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &ConnectionAdmin{
		store: store, opts: opts,
		tests:   newTestLimiter(opts.TestsPerMinute, opts.Now),
		limiter: newConnLimiter(0),
	}
}

// slotKey is the limiter key of a test. Values that are not saved yet have
// no connection id: their test takes a slot of the project, under a negative
// key that no connection id can be.
func slotKey(c *Connection) int64 {
	if c.ID == 0 {
		return -c.ProjectID
	}
	return c.ID
}

// Plugins returns the names of the project plugins that serve connections,
// sorted, for the form.
func (a *ConnectionAdmin) Plugins() []string {
	var out []string
	for name, be := range a.opts.Plugins {
		if _, err := connectionPlugin(be); err != nil {
			continue
		}
		if plugin, ok := strings.CutPrefix(name, "plugin:"); ok {
			out = append(out, plugin)
		}
	}
	sort.Strings(out)
	return out
}

// Fields returns the field list of a project plugin. A plugin that this
// server does not load, or that serves no connection, is ErrPluginNotAllowed;
// the reason goes to the server log only, because it can hold text of the
// plugin.
func (a *ConnectionAdmin) Fields(plugin string) ([]ConnectionField, error) {
	_, fields, err := a.plugin(plugin)
	return fields, err
}

func (a *ConnectionAdmin) plugin(plugin string) (ConnectionCaller, []ConnectionField, error) {
	be, ok := a.opts.Plugins["plugin:"+plugin]
	if !ok {
		return nil, nil, ErrPluginNotAllowed
	}
	cb, err := connectionPlugin(be)
	if err != nil {
		slog.Warn("fleet: a project plugin cannot serve connections", "plugin", plugin, "error", err)
		return nil, nil, ErrPluginNotAllowed
	}
	// A plugin that restarted since the check has no field list now: nil.
	fields, _ := cb.ConnectionFields()
	return cb, fields, nil
}

// connectionPlugin returns be as a backend that serves connections, or the
// reason that it does not.
func connectionPlugin(be Backend) (ConnectionCaller, error) {
	if err := servesConnections(be); err != nil {
		return nil, err
	}
	cb, ok := be.(ConnectionCaller)
	if !ok {
		return nil, ErrPluginNotAllowed
	}
	return cb, nil
}

// List returns the live connections of the project, credentials sealed, with
// the settings that Get shows.
func (a *ConnectionAdmin) List(ctx context.Context, tenantID, projectID int64) ([]*Connection, error) {
	var out []*Connection
	err := a.store.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		rows, err := sqlcgen.New(tx).ListFleetConnections(ctx, projectID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			c, err := connectionRowToModel(row)
			if err != nil {
				return err
			}
			a.hideSecretSettings(c)
			out = append(out, c)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("fleet: list connections: %w", err)
	}
	return out, nil
}

// Get returns a live connection of the project, credentials sealed. A
// setting whose field the plugin now declares secret is left out, and with no
// field list no setting is shown (hideSecretSettings); the update reads the
// stored values itself.
func (a *ConnectionAdmin) Get(ctx context.Context, tenantID, projectID, id int64) (*Connection, error) {
	c, err := a.store.Get(db.WithTenant(ctx, tenantID), projectID, id)
	if err != nil {
		return nil, err
	}
	a.hideSecretSettings(c)
	return c, nil
}

// hideSecretSettings leaves out the settings of c that the current field
// list of its plugin declares secret, as after a plugin update that made a
// plain field secret. With no field list (the plugin is not loaded, or its
// list cannot be read, for example during a restart) the host cannot tell
// which settings are secret now, so it shows none: c.Settings is empty.
func (a *ConnectionAdmin) hideSecretSettings(c *Connection) {
	fields, ok := a.currentFields(c.Plugin)
	if !ok {
		c.Settings = map[string]string{}
		return
	}
	c.Settings = shownSettings(fields, c.Settings)
}

// currentFields returns the field list of the plugin now, and false when
// there is none.
func (a *ConnectionAdmin) currentFields(plugin string) ([]ConnectionField, bool) {
	be, ok := a.opts.Plugins["plugin:"+plugin]
	if !ok {
		return nil, false
	}
	cf, ok := be.(ConnectionFielder)
	if !ok {
		return nil, false
	}
	fields, err := cf.ConnectionFields()
	if err != nil {
		return nil, false
	}
	return fields, true
}

// shownSettings returns the settings without the keys of secret fields.
func shownSettings(fields []ConnectionField, settings map[string]string) map[string]string {
	secret := map[string]bool{}
	for _, f := range fields {
		if f.Type == FieldSecret {
			secret[f.Key] = true
		}
	}
	out := make(map[string]string, len(settings))
	for k, v := range settings {
		if !secret[k] {
			out[k] = v
		}
	}
	return out
}

// CreateConnection checks the values against the field list of the plugin,
// runs the connection test, and saves the connection when the test passed.
// The result of the test is returned also when it did not pass. In one
// transaction: the grant read, the project lock, the count against the
// limit, the insert and the audit row.
func (a *ConnectionAdmin) CreateConnection(ctx context.Context, tenantID int64, in ConnectionCreate, actor projectadmin.Actor) (*Connection, TestResult, error) {
	if err := validConnectionName(in.Name); err != nil {
		return nil, TestResult{}, err
	}
	if err := a.checkProjectAndGrant(ctx, tenantID, in.ProjectID); err != nil {
		return nil, TestResult{}, fmt.Errorf("fleet: create connection: %w", err)
	}
	if err := a.checkNameFree(ctx, tenantID, in.ProjectID, 0, in.Name); err != nil {
		return nil, TestResult{}, err
	}
	in.Settings, in.Secrets = nonEmpty(in.Settings), nonEmpty(in.Secrets)
	cb, fields, err := a.plugin(in.Plugin)
	if err != nil {
		return nil, TestResult{}, err
	}
	if err := checkConnectionValues(ctx, fields, in.Settings, in.Secrets, a.opts.Policy, a.opts.Resolver); err != nil {
		return nil, TestResult{}, err
	}
	candidate := &Connection{TenantID: tenantID, ProjectID: in.ProjectID, Name: in.Name, Plugin: in.Plugin, Settings: in.Settings, Secrets: in.Secrets}
	res, err := a.testValues(ctx, cb, candidate)
	if err != nil {
		return nil, res, err
	}
	var out *Connection
	err = a.store.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		if err := a.checkGrant(ctx, tx, tenantID, in.ProjectID); err != nil {
			return err
		}
		q := sqlcgen.New(tx)
		if err := q.LockProjectForAllocationCap(ctx, in.ProjectID); err != nil {
			return err
		}
		n, err := q.CountLiveFleetConnections(ctx, in.ProjectID)
		if err != nil {
			return err
		}
		if a.opts.MaxPerProject > 0 && n >= int64(a.opts.MaxPerProject) {
			return ErrConnectionLimit
		}
		c, err := a.store.createTx(ctx, tx, in)
		if err != nil {
			return err
		}
		out = c
		return actor.Audit(ctx, tx, tenantID, in.ProjectID, actionConnectionCreate, strconv.FormatInt(c.ID, 10), map[string]any{
			"name": c.Name, "plugin": c.Plugin, "setting_keys": sortedKeys(in.Settings), "secret_keys": sortedKeys(in.Secrets),
		})
	})
	if err != nil {
		return nil, res, fmt.Errorf("fleet: create connection: %w", err)
	}
	return out, res, nil
}

// ConnectionChange is a change of a connection. A nil Name keeps the name.
// A nil Settings keeps the stored plain values; a non-nil one replaces all of
// them. Secrets replaces the named secrets; a secret that it does not name,
// or names with "", keeps its stored value. A stored value whose field has
// another type in the field list now is dropped, never moved: the owner
// enters it again.
type ConnectionChange struct {
	Name     *string
	Settings map[string]string
	Secrets  Secrets
	// ClearSecrets are the keys of stored secrets to remove. Each must be an
	// optional secret or key pair field; an empty value in Secrets keeps the
	// stored secret and never clears it.
	ClearSecrets []string
}

// checkClearSecrets refuses a key to clear that is not a valid key, that is
// not an optional secret or key pair field of fields, or that the change
// also sets.
func checkClearSecrets(fields []ConnectionField, ch ConnectionChange) error {
	byKey := make(map[string]ConnectionField, len(fields))
	for _, f := range fields {
		byKey[f.Key] = f
	}
	for _, k := range ch.ClearSecrets {
		f, err := fieldOf(byKey, k)
		switch {
		case err != nil:
			return err
		case !storedAsSecret(f.Type):
			return fieldError(k, "only a secret can be cleared.")
		case f.Required:
			return fieldError(k, "a required secret cannot be cleared; enter a new value instead.")
		case ch.Secrets[k] != "":
			return fieldError(k, "a secret cannot be cleared and set in one change.")
		}
	}
	return nil
}

// UpdateConnection changes a connection of version expectedVersion. The
// merged values are checked and tested before the transaction; the
// transaction stores them only while the connection still has that version.
// A change of a field that is locked while servers run needs no row of the
// connection that is not released: checked before the address check, the
// test limit and the plugin test, and again in the transaction. After the
// commit it tells the plugin to drop its client of the connection.
func (a *ConnectionAdmin) UpdateConnection(ctx context.Context, tenantID, projectID, id, expectedVersion int64, ch ConnectionChange, actor projectadmin.Actor) (*Connection, TestResult, error) {
	if err := a.checkProjectAndGrant(ctx, tenantID, projectID); err != nil {
		return nil, TestResult{}, fmt.Errorf("fleet: update connection: %w", err)
	}
	// The stored values, with no setting left out: the merge keeps each
	// value only in the form that the field list says now.
	cur, err := a.store.Get(db.WithTenant(ctx, tenantID), projectID, id)
	if err != nil {
		return nil, TestResult{}, err
	}
	if cur.Version != expectedVersion {
		return nil, TestResult{}, ErrConnectionStale
	}
	name := cur.Name
	if ch.Name != nil {
		name = *ch.Name
	}
	if err := validConnectionName(name); err != nil {
		return nil, TestResult{}, err
	}
	if name != cur.Name {
		if err := a.checkNameFree(ctx, tenantID, projectID, id, name); err != nil {
			return nil, TestResult{}, err
		}
	}
	cb, candidate, locked, err := a.prepareChange(ctx, tenantID, projectID, cur, name, ch)
	if err != nil {
		return nil, TestResult{}, err
	}
	settings, secrets := candidate.Settings, candidate.Secrets
	res, err := a.testValues(ctx, cb, candidate)
	if err != nil {
		return nil, res, err
	}
	var out *Connection
	err = a.store.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		if err := a.checkGrant(ctx, tx, tenantID, projectID); err != nil {
			return err
		}
		q := sqlcgen.New(tx)
		row, err := lockForChange(ctx, q, projectID, id)
		if err != nil {
			return err
		}
		if row.Version != expectedVersion {
			return ErrConnectionStale
		}
		if locked {
			if err := noUnreleasedRows(ctx, q, id); err != nil {
				return err
			}
		}
		rawSettings, err := json.Marshal(nonNil(settings))
		if err != nil {
			return err
		}
		credentials, err := sealCredentials(a.store.cipher, projectID, id, secrets)
		if err != nil {
			return err
		}
		updated, err := q.UpdateFleetConnection(ctx, sqlcgen.UpdateFleetConnectionParams{
			ID: id, Name: name, Settings: rawSettings, Credentials: credentials, LockedChanged: locked,
		})
		if err != nil {
			return connectionNameError(err)
		}
		if out, err = connectionRowToModel(updated); err != nil {
			return err
		}
		// Each save passed a test, so the failed stops that the cleanup job
		// counted may have been a fault that the owner has now repaired: an
		// operator release needs a new count. The project lock that the
		// release takes too keeps the two in order.
		if err := q.ResetConnectionStopFailures(ctx, &id); err != nil {
			return err
		}
		return actor.Audit(ctx, tx, tenantID, projectID, actionConnectionUpdate, strconv.FormatInt(id, 10), map[string]any{
			"name": name, "plugin": cur.Plugin, "setting_keys": sortedKeys(settings),
			"replaced_secret_keys": sortedKeys(nonEmpty(ch.Secrets)), "cleared_secret_keys": clearedKeys(ch.ClearSecrets),
			"locked_field_changed": locked,
		})
	})
	if err != nil {
		return nil, res, fmt.Errorf("fleet: update connection: %w", err)
	}
	a.forget(ctx, cb, id)
	return out, res, nil
}

// DeleteConnection deletes a connection that no server and no live fleet
// uses. Under the project lock it locks the row, counts the rows that are not
// released (a failed row that may run included) and the live fleets, then
// removes the credentials and marks the row deleted. After the commit it
// tells the plugin to drop its client of the connection. It reads no grant on
// purpose: an owner whose grant was removed can still delete the connection
// and its sealed credentials.
func (a *ConnectionAdmin) DeleteConnection(ctx context.Context, tenantID, projectID, id int64, actor projectadmin.Actor) error {
	var plugin string
	err := a.store.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		row, err := lockForChange(ctx, q, projectID, id)
		if err != nil {
			return err
		}
		if err := noUnreleasedRows(ctx, q, id); err != nil {
			return err
		}
		fleets, err := q.CountLiveFleetsOnConnection(ctx, &id)
		if err != nil {
			return err
		}
		if fleets > 0 {
			return ErrConnectionHasFleets
		}
		if _, err := q.SoftDeleteFleetConnection(ctx, id); err != nil {
			return err
		}
		plugin = row.Plugin
		return actor.Audit(ctx, tx, tenantID, projectID, actionConnectionDelete, strconv.FormatInt(id, 10), map[string]any{
			"name": row.Name, "plugin": row.Plugin,
		})
	})
	if err != nil {
		return fmt.Errorf("fleet: delete connection: %w", err)
	}
	if cb, _, err := a.plugin(plugin); err == nil {
		a.forget(ctx, cb, id)
	}
	return nil
}

// lockForChange takes the project lock, then locks the live connection row.
// A start takes the same project lock, so a change and a start of the
// project wait for each other.
func lockForChange(ctx context.Context, q *sqlcgen.Queries, projectID, id int64) (sqlcgen.FleetConnection, error) {
	if err := q.LockProjectForAllocationCap(ctx, projectID); err != nil {
		return sqlcgen.FleetConnection{}, err
	}
	row, err := q.LockFleetConnectionForChange(ctx, sqlcgen.LockFleetConnectionForChangeParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.FleetConnection{}, ErrConnectionNotFound
	}
	return row, err
}

// checkLockedFree refuses a change of a field that is locked while servers
// run when a row of the connection is not released (ErrConnectionInUse). It
// runs before the address check, the test limit and the plugin call, so the
// plugin never gets a locked value that the save must refuse. The save reads
// the rows again under the project lock.
func (a *ConnectionAdmin) checkLockedFree(ctx context.Context, tenantID, id int64, locked bool) error {
	if !locked {
		return nil
	}
	return a.store.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		return noUnreleasedRows(ctx, sqlcgen.New(tx), id)
	})
}

func noUnreleasedRows(ctx context.Context, q *sqlcgen.Queries, id int64) error {
	n, err := q.CountUnreleasedAllocationsForConnection(ctx, &id)
	if err != nil {
		return err
	}
	if n > 0 {
		return ErrConnectionInUse
	}
	return nil
}

// TestSavedConnection tests the stored values of a connection with the test
// limit and timeout, and stores the result as its health.
func (a *ConnectionAdmin) TestSavedConnection(ctx context.Context, tenantID, projectID, id int64) (TestResult, error) {
	if err := a.checkProjectAndGrant(ctx, tenantID, projectID); err != nil {
		return TestResult{}, fmt.Errorf("fleet: test connection: %w", err)
	}
	c, cb, fields, err := a.openSaved(ctx, tenantID, projectID, id)
	if err != nil {
		return TestResult{}, err
	}
	// The test limit comes before the address check, because the check can
	// resolve a name: a refused address uses one test of the project and
	// calls no plugin.
	if !a.tests.allow(projectID) {
		return TestResult{}, ErrConnectionTestLimit
	}
	if err := a.checkStoredAddress(ctx, fields, c, a.opts.TestTimeout); err != nil {
		a.storeTestHealth(ctx, c, HealthClass(TestResult{}, err))
		return TestResult{}, err
	}
	res, testErr := a.runTest(ctx, cb, c, a.opts.TestTimeout)
	if errors.Is(testErr, ErrConnectionBusy) {
		return res, testErr // no test ran: the health stays
	}
	a.storeTestHealth(ctx, c, HealthClass(res, testErr))
	return res, testErr
}

// storeTestHealth stores the health of a test. A failed write never hides
// the result of the test: the caller gets the test, and the log names the
// connection only.
func (a *ConnectionAdmin) storeTestHealth(ctx context.Context, c *Connection, class string) {
	if err := a.storeHealth(ctx, c, class); err != nil {
		slog.WarnContext(ctx, "fleet: the health of a connection test cannot be stored", "connection_id", c.ID, "error", err)
	}
}

// checkStoredAddress checks each URL setting of a saved connection with the
// address policy of this host, as the save does. The operator can make the
// allow-list or the port list narrower after the save, and a plugin can have
// no address check of its own, so the host calls no plugin with an address
// that it refuses now. A name is resolved again, within the limit of one
// plugin call (timeout, or the smaller limit of a job call). The error is
// fixed: ErrConnectionTimeout for a lookup cut by its limit,
// ErrConnectionUnreachable for a name that does not resolve, and
// ErrConnectionAddressRefused for an address that the policy refuses.
func (a *ConnectionAdmin) checkStoredAddress(ctx context.Context, fields []ConnectionField, c *Connection, timeout time.Duration) error {
	if timeout = pluginCallTimeout(ctx, timeout); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for _, f := range fields {
		v := c.Settings[f.Key]
		if f.Type != FieldURL || v == "" {
			continue
		}
		err := netguard.CheckURL(ctx, v, a.opts.Policy, a.opts.Resolver)
		if err == nil {
			continue
		}
		switch {
		case ctx.Err() != nil:
			return ErrConnectionTimeout
		case errors.Is(err, netguard.ErrLookupFailed):
			return ErrConnectionUnreachable
		}
		return ErrConnectionAddressRefused
	}
	return nil
}

// TestCreateValues tests the values of a create form, in the order of the
// create: the project and the grant, the values and their addresses, the
// test limit, then the plugin test. It saves nothing and writes no health.
// As TestSavedConnection, a test that did not pass is the result, or the
// connection error of the plugin.
func (a *ConnectionAdmin) TestCreateValues(ctx context.Context, tenantID int64, in ConnectionCreate) (TestResult, error) {
	if err := a.checkProjectAndGrant(ctx, tenantID, in.ProjectID); err != nil {
		return TestResult{}, fmt.Errorf("fleet: test connection values: %w", err)
	}
	settings, secrets := nonEmpty(in.Settings), nonEmpty(in.Secrets)
	cb, fields, err := a.plugin(in.Plugin)
	if err != nil {
		return TestResult{}, err
	}
	if err := checkConnectionValues(ctx, fields, settings, secrets, a.opts.Policy, a.opts.Resolver); err != nil {
		return TestResult{}, err
	}
	return a.testUnsaved(ctx, cb, &Connection{TenantID: tenantID, ProjectID: in.ProjectID, Plugin: in.Plugin, Settings: settings, Secrets: secrets})
}

// TestChangeValues tests a change of a saved connection, in the order of the
// update: the typed values over the stored ones (an empty secret keeps the
// stored secret, and ClearSecrets applies with the rules of the update). A
// change of a locked field while a server of the connection can run is
// ErrConnectionInUse before any call, as in the update. It saves nothing and
// writes no health.
func (a *ConnectionAdmin) TestChangeValues(ctx context.Context, tenantID, projectID, id int64, ch ConnectionChange) (TestResult, error) {
	if err := a.checkProjectAndGrant(ctx, tenantID, projectID); err != nil {
		return TestResult{}, fmt.Errorf("fleet: test connection values: %w", err)
	}
	cur, err := a.store.Get(db.WithTenant(ctx, tenantID), projectID, id)
	if err != nil {
		return TestResult{}, err
	}
	cb, candidate, _, err := a.prepareChange(ctx, tenantID, projectID, cur, cur.Name, ch)
	if err != nil {
		return TestResult{}, err
	}
	return a.testUnsaved(ctx, cb, candidate)
}

// prepareChange is the part of UpdateConnection and TestChangeValues before
// the test: it merges the change over the stored values with the secret rule
// of secretsForAddress, and runs the checks. It returns the plugin, the values
// to test, and whether a locked field changed.
func (a *ConnectionAdmin) prepareChange(ctx context.Context, tenantID, projectID int64, cur *Connection, name string, ch ConnectionChange) (ConnectionCaller, *Connection, bool, error) {
	cb, fields, err := a.plugin(cur.Plugin)
	if err != nil {
		return nil, nil, false, err
	}
	if err := checkClearSecrets(fields, ch); err != nil {
		return nil, nil, false, err
	}
	if err := a.store.Open(cur); err != nil {
		return nil, nil, false, err
	}
	settings, secrets := mergeConnectionValues(fields, cur, ch)
	if secrets, err = secretsForAddress(fields, cur, settings, secrets, ch); err != nil {
		return nil, nil, false, err
	}
	locked := lockedFieldChanged(fields, cur, settings, secrets)
	if err := a.checkLockedFree(ctx, tenantID, cur.ID, locked); err != nil {
		return nil, nil, false, err
	}
	if err := checkConnectionValues(ctx, fields, settings, secrets, a.opts.Policy, a.opts.Resolver); err != nil {
		return nil, nil, false, err
	}
	candidate := &Connection{
		ID: cur.ID, Version: cur.Version, TenantID: tenantID, ProjectID: projectID,
		Name: name, Plugin: cur.Plugin, Settings: settings, Secrets: secrets,
	}
	return cb, candidate, locked, nil
}

// testUnsaved runs the test of values that are not saved, with the test
// limit and timeout, and stores nothing.
func (a *ConnectionAdmin) testUnsaved(ctx context.Context, cb ConnectionCaller, c *Connection) (TestResult, error) {
	if !a.tests.allow(c.ProjectID) {
		return TestResult{}, ErrConnectionTestLimit
	}
	return a.runTest(ctx, cb, c, a.opts.TestTimeout)
}

// ProbeConnection is the health probe of the cleanup job: a test of the
// stored values with timeout and no test limit. It stores the result as the
// health of the version that it tested. A test that did not pass returns
// its connection error and is recorded as a failed plugin call under ctx
// (JobPluginCallFailed), so the job counts the failure; a health write that
// fails after a test that passed is no failure of the plugin. A busy
// connection, a connection that is gone, and values that this host cannot
// open return nil with no plugin call. A plugin that cannot answer now (down,
// or with no field list) stores the health "plugin" and returns nil. A
// stored address that this host refuses now, or whose lookup fails, is the
// error of the probe and its health, with no plugin call; a failed or cut
// lookup is recorded under ctx (JobLookupFailed), so the probe part counts
// it.
func (a *ConnectionAdmin) ProbeConnection(ctx context.Context, tenantID, projectID, id int64, timeout time.Duration) error {
	c, cb, fields, err := a.openSaved(ctx, tenantID, projectID, id)
	if err != nil {
		if errors.Is(err, ErrConnectionNotFound) {
			return nil
		}
		if c != nil {
			return a.storeHealth(ctx, c, HealthClass(TestResult{}, err))
		}
		return err
	}
	var res TestResult
	testErr := a.checkStoredAddress(ctx, fields, c, timeout)
	if errors.Is(testErr, ErrConnectionTimeout) || errors.Is(testErr, ErrConnectionUnreachable) {
		noteLookupFailure(ctx)
	}
	if testErr == nil {
		res, testErr = a.runTest(ctx, cb, c, timeout)
		if errors.Is(testErr, ErrConnectionBusy) {
			return nil // calls run on the connection now; the next sweep probes it
		}
		if testErr == nil && !res.Passed() {
			notePluginFailure(ctx) // the plugin answered that the test did not pass
		}
	}
	// The health of a probe that timed out is stored too, also when the job
	// ended the context of the call at the same time.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ResultWriteTimeout)
	defer cancel()
	storeErr := a.storeHealth(wctx, c, HealthClass(res, testErr))
	return errors.Join(probeError(res, testErr), storeErr)
}

// probeError is the error of a probe whose test did not pass: the fixed
// error of the test, or the connection error of the check that failed.
func probeError(res TestResult, testErr error) error {
	switch {
	case testErr != nil:
		return testErr
	case !res.Reachable:
		return ErrConnectionUnreachable
	case !res.CredentialsOK:
		return ErrConnectionCredentials
	case !res.Passed():
		return ErrConnectionPermissions
	}
	return nil
}

// openSaved reads and opens a saved connection, and returns the plugin and
// its field list. On an error after the read, it returns the connection too,
// so a probe can store the health. An empty field list means that the plugin
// cannot answer now (a supervisor with no live plugin gives none), so it is
// ErrPluginNotAllowed, as for a plugin that is down.
func (a *ConnectionAdmin) openSaved(ctx context.Context, tenantID, projectID, id int64) (*Connection, ConnectionCaller, []ConnectionField, error) {
	c, err := a.store.Get(db.WithTenant(ctx, tenantID), projectID, id)
	if err != nil {
		return nil, nil, nil, err
	}
	cb, fields, err := a.plugin(c.Plugin)
	if err != nil {
		return c, nil, nil, err
	}
	if len(fields) == 0 {
		return c, nil, nil, ErrPluginNotAllowed
	}
	if err := a.store.Open(c); err != nil {
		return c, nil, nil, err
	}
	return c, cb, fields, nil
}

// storeHealth writes the health of the version of c. A change or a delete
// since the read makes it a no-op.
func (a *ConnectionAdmin) storeHealth(ctx context.Context, c *Connection, class string) error {
	return a.store.pool.Q(db.WithTenant(ctx, c.TenantID), func(tx pgx.Tx) error {
		_, err := sqlcgen.New(tx).SetFleetConnectionHealth(ctx, sqlcgen.SetFleetConnectionHealthParams{
			ID: c.ID, Version: c.Version, HealthClass: &class,
		})
		return err
	})
}

// HealthClass is the fixed class of a connection test: "ok", the class of
// its error, or the class of the first check that did not pass. It is the
// stored health of a test, and the class that the API and the control panel
// show for a test that did not pass. A text of the plugin never reaches it:
// an error with no class is "plugin".
func HealthClass(res TestResult, err error) string {
	switch {
	case err == nil && res.Passed():
		return "ok"
	case err == nil && !res.Reachable:
		return ErrConnectionUnreachable.Class()
	case err == nil && !res.CredentialsOK:
		return ErrConnectionCredentials.Class()
	case err == nil:
		return ErrConnectionPermissions.Class()
	case errors.Is(err, context.DeadlineExceeded):
		return ErrConnectionTimeout.Class()
	case errors.Is(err, ErrCredentialsNotOpened):
		return ErrConnectionCredentials.Class()
	}
	if class := ConnectionErrorClass(err); class != "" {
		return class
	}
	return ErrConnectionPlugin.Class()
}

// testValues runs the test of values that are not saved yet, with the test
// limit and timeout. An error or a result that did not pass stops the save.
func (a *ConnectionAdmin) testValues(ctx context.Context, cb ConnectionCaller, c *Connection) (TestResult, error) {
	if !a.tests.allow(c.ProjectID) {
		return TestResult{}, ErrConnectionTestLimit
	}
	res, err := a.runTest(ctx, cb, c, a.opts.TestTimeout)
	if err != nil {
		return res, err
	}
	if !res.Passed() {
		return res, ErrConnectionTestFailed
	}
	return res, nil
}

// runTest runs one test with timeout, in a call slot of the connection. A
// connection with no free slot is refused at once with ErrConnectionBusy.
// The error is a fixed error: a text of the plugin never reaches the caller.
func (a *ConnectionAdmin) runTest(ctx context.Context, cb ConnectionCaller, c *Connection, timeout time.Duration) (TestResult, error) {
	release, ok := a.limiter.tryAcquire(slotKey(c))
	if !ok {
		return TestResult{}, ErrConnectionBusy
	}
	defer release()
	if timeout = pluginCallTimeout(ctx, timeout); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var res TestResult
	err := noted(ctx, cb, func(ctx context.Context) error {
		var err error
		res, err = cb.TestConnection(ctx, c)
		return err
	})
	if err != nil {
		return TestResult{}, fixedError(err)
	}
	return res, nil
}

// forget tells the plugin to drop its client of the connection, with the
// forget timeout, also when the caller's context has ended. It is best
// effort: a client that the plugin keeps has the old version, and the plugin
// closes it when a newer version arrives.
func (a *ConnectionAdmin) forget(ctx context.Context, cb ConnectionCaller, id int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectionForgetTimeout)
	defer cancel()
	release, err := a.limiter.acquire(ctx, id)
	if err != nil {
		slog.Warn("fleet: the plugin did not drop its client of a connection", "connection_id", id, "error", err)
		return
	}
	defer release()
	if err := cb.ForgetConnection(ctx, id); err != nil {
		slog.Warn("fleet: the plugin did not drop its client of a connection", "connection_id", id, "error", fixedError(err))
	}
}

// checkGrant is the uncached read of the fleet_connections grant.
// checkProjectAndGrant checks, in one short read, that the project is a live
// project of the tenant and that the tenant has the grant. It runs before
// any limiter, plugin call or address lookup, so a caller for another
// project, or with no grant, uses no test budget and causes no call.
func (a *ConnectionAdmin) checkProjectAndGrant(ctx context.Context, tenantID, projectID int64) error {
	return a.store.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		live, err := sqlcgen.New(tx).IsLiveProjectOfTenant(ctx, projectID)
		if err != nil {
			return err
		}
		if !live {
			return ErrProjectNotFound
		}
		return a.checkGrant(ctx, tx, tenantID, projectID)
	})
}

// connectionFeatures are the grants that a connection write and a test need:
// the fleets of the project and the connections of the tenant.
var connectionFeatures = []rbac.Feature{rbac.FeatureDedicatedServers, rbac.FeatureFleetConnections}

// ConnectionGrantOff reads each grant of connectionFeatures in tx, with no
// cache, and returns the first one that is off, or "" when all are on. A
// server on a connection needs all of them.
func ConnectionGrantOff(ctx context.Context, tx pgx.Tx, grants TxGrantReader, tenantID, projectID int64) (rbac.Feature, error) {
	for _, feature := range connectionFeatures {
		ok, err := grants.FeatureGrantedTx(ctx, tx, tenantID, projectID, feature)
		if err != nil {
			return "", err
		}
		if !ok {
			return feature, nil
		}
	}
	return "", nil
}

// checkGrant reads each grant of connectionFeatures in tx, with no cache.
func (a *ConnectionAdmin) checkGrant(ctx context.Context, tx pgx.Tx, tenantID, projectID int64) error {
	if a.opts.Grants == nil {
		return fmt.Errorf("%w: no grant reader", ErrFeatureRevoked)
	}
	for _, feature := range connectionFeatures {
		ok, err := a.opts.Grants.FeatureGrantedTx(ctx, tx, tenantID, projectID, feature)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", ErrFeatureRevoked, feature)
		}
	}
	return nil
}

// mergeConnectionValues merges a change with the stored values of cur,
// whose secrets are open. A stored value is kept only in the form that the
// field list says now, so a secret is never moved to the settings and a
// plain value never to the credentials.
func mergeConnectionValues(fields []ConnectionField, cur *Connection, ch ConnectionChange) (map[string]string, Secrets) {
	types := make(map[string]FieldType, len(fields))
	for _, f := range fields {
		types[f.Key] = f.Type
	}
	settings := map[string]string{}
	if ch.Settings != nil {
		maps.Copy(settings, nonEmpty(ch.Settings))
	} else {
		for k, v := range cur.Settings {
			if t, ok := types[k]; ok && storedAsSetting(t) {
				settings[k] = v
			}
		}
	}
	secrets := Secrets{}
	for k, v := range cur.Secrets {
		if t, ok := types[k]; ok && storedAsSecret(t) {
			secrets[k] = v
		}
	}
	for k, v := range ch.Secrets {
		if v != "" {
			secrets[k] = v
		}
	}
	for _, k := range ch.ClearSecrets {
		delete(secrets, k)
	}
	return settings, secrets
}

// retypeSecretReason is the fixed reason of the field error for a secret
// that a change must type again.
//
// #nosec G101 -- This is the text of a field error, not a credential value.
const retypeSecretReason = "Enter this secret again, because a setting of the connection changed."

// settingChanged reports whether a setting value of fields has another value
// in settings than in cur. It fails closed: each field counts, unless the
// plugin marks it NotAddress on a type that MarkAllowed allows.
func settingChanged(fields []ConnectionField, cur *Connection, settings map[string]string) bool {
	for _, f := range fields {
		if storedAsSetting(f.Type) && !notAddress(f) && settings[f.Key] != cur.Settings[f.Key] {
			return true
		}
	}
	return false
}

// checkTypedSecretKeys refuses a typed secret whose key is not a secret field
// of fields, with the errors of checkConnectionValues, so no such key is
// dropped with no error.
func checkTypedSecretKeys(fields []ConnectionField, typed Secrets) error {
	byKey := make(map[string]ConnectionField, len(fields))
	for _, f := range fields {
		byKey[f.Key] = f
	}
	for _, k := range slices.Sorted(maps.Keys(typed)) {
		f, err := fieldOf(byKey, k)
		if err != nil {
			return err
		}
		if !storedAsSecret(f.Type) {
			return fieldError(k, "is not a secret.")
		}
	}
	return nil
}

// secretsForAddress keeps the stored secrets only while each setting keeps
// its stored value, or changes only in fields that the plugin marks
// NotAddress: a stored secret never goes to a target that a changed setting
// chose. After another change each secret must be typed again in the change:
// a required secret, or a key pair that keeps its key id, that is not typed
// is refused with a field error; an optional secret is removed. A key pair
// with a new key id needs its secret key again in every case.
func secretsForAddress(fields []ConnectionField, cur *Connection, settings map[string]string, secrets Secrets, ch ConnectionChange) (Secrets, error) {
	if err := checkTypedSecretKeys(fields, ch.Secrets); err != nil {
		return nil, err
	}
	if !settingChanged(fields, cur, settings) {
		for _, f := range fields {
			if f.Type == FieldKeyPair && settings[f.Key] != "" && settings[f.Key] != cur.Settings[f.Key] && ch.Secrets[f.Key] == "" {
				return nil, fieldError(f.Key, retypeSecretReason)
			}
		}
		return secrets, nil
	}
	out := Secrets{}
	for _, f := range fields {
		if !storedAsSecret(f.Type) {
			continue
		}
		if v := ch.Secrets[f.Key]; v != "" {
			out[f.Key] = v
			continue
		}
		if f.Required || (f.Type == FieldKeyPair && settings[f.Key] != "") {
			return nil, fieldError(f.Key, retypeSecretReason)
		}
	}
	return out, nil
}

// lockedFieldChanged reports whether a field that is locked while servers
// run has another value in the merged values than in cur. A value is read in
// both stored forms, so a key that a plugin update moved from the settings
// to the credentials (or back) is compared by its value, not by its place.
// A key pair keeps two values under one key and is compared in both places.
func lockedFieldChanged(fields []ConnectionField, cur *Connection, settings map[string]string, secrets Secrets) bool {
	for _, f := range fields {
		if !f.LockedWhileActive {
			continue
		}
		if f.Type == FieldKeyPair {
			if settings[f.Key] != cur.Settings[f.Key] || secrets[f.Key] != cur.Secrets[f.Key] {
				return true
			}
			continue
		}
		if storedValue(settings, secrets, f.Key) != storedValue(cur.Settings, cur.Secrets, f.Key) {
			return true
		}
	}
	return false
}

// storedValue is the value of key k in the settings or, when it has none
// there, in the credentials.
func storedValue(settings map[string]string, secrets Secrets, k string) string {
	if v := settings[k]; v != "" {
		return v
	}
	return secrets[k]
}

func validConnectionName(name string) error {
	if strings.TrimSpace(name) == "" || len(name) > maxConnectionName || !ValidText(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return ErrConnectionNameInvalid
	}
	return nil
}

// clearedKeys returns the sorted keys to clear, once each, never nil.
func clearedKeys(keys []string) []string {
	out := slices.Compact(slices.Sorted(slices.Values(keys)))
	if out == nil {
		return []string{}
	}
	return out
}

// sortedKeys returns the sorted keys of m, never nil, so the audit row has
// [] and not null.
func sortedKeys[M ~map[string]string](m M) []string {
	keys := slices.Sorted(maps.Keys(m))
	if keys == nil {
		return []string{}
	}
	return keys
}

// nonEmpty returns the entries of m whose value is not "": an empty form
// field is no value.
func nonEmpty[M ~map[string]string](m M) M {
	out := M{}
	for k, v := range m {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

// testLimiter counts the tests of each project on this host in the last
// minute.
type testLimiter struct {
	max int
	now func() time.Time
	mu  sync.Mutex
	hit map[int64][]time.Time
}

func newTestLimiter(maxPerMinute int, now func() time.Time) *testLimiter {
	return &testLimiter{max: maxPerMinute, now: now, hit: map[int64][]time.Time{}}
}

// allow records a test of the project and reports whether it is within the
// limit.
func (l *testLimiter) allow(projectID int64) bool {
	if l.max <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	recent := slices.DeleteFunc(l.hit[projectID], func(t time.Time) bool { return now.Sub(t) >= time.Minute })
	if len(recent) >= l.max {
		l.hit[projectID] = recent
		return false
	}
	l.hit[projectID] = append(recent, now)
	return true
}
