package fleet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/rbac"
)

// The errors of a start or stop on a project connection. A call for a
// connection never falls back to the platform default: each of these ends it.
var (
	// ErrConnectionGone is a connection that was deleted (or is not visible
	// to the tenant) when the call read it.
	ErrConnectionGone = errors.New("fleet: the backend connection of the fleet was deleted")
	// ErrConnectionChanged is a connection whose locked fields changed after
	// the start read it. The next try reads the new row.
	ErrConnectionChanged = errors.New("fleet: the backend connection of the fleet changed during the start")
	// ErrConnectionBusy is a connection with as many calls in progress on
	// this host as FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT allows.
	ErrConnectionBusy = errors.New("fleet: the backend connection of the fleet has too many calls in progress")
	// ErrFeatureRevoked is a feature grant of the fleet backend that is off.
	ErrFeatureRevoked = errors.New("fleet: the feature grant of the fleet backend is off")
	// ErrDedicatedServersOff is the dedicated_servers grant of the project
	// that is off: no game server of the project starts. It is an
	// ErrFeatureRevoked with its own text.
	ErrDedicatedServersOff = fmt.Errorf("fleet: the dedicated_servers grant is off: %w", ErrFeatureRevoked)
	// ErrNoPlatformDefault is a fleet with no connection on a server with no
	// platform default backend for it.
	ErrNoPlatformDefault = errors.New("fleet: the fleet has no backend")
	// ErrPluginNotAllowed is a connection whose plugin is not in
	// FLEET_PROJECT_PLUGINS, or not running, or not able to serve it.
	ErrPluginNotAllowed = errors.New("fleet: the fleet backend is not available")
	// ErrServerSetKeyOnConnection is a fleet on a connection whose config
	// sets the namespace or a selector.ggscale.dev/ label: the plugin decides
	// them from the connection, and a fleet config must not move a start.
	ErrServerSetKeyOnConnection = errors.New("fleet: a fleet on a project connection must not set the namespace or a selector.ggscale.dev/ key")
)

// ConnectionRef names the connection that the first read of a start found:
// its id and its locked version. The insert of the row reads the connection
// again and stops when the locked version is not the same.
type ConnectionRef struct {
	ID            int64
	LockedVersion int64
}

// TxGrantReader reads a feature grant row in a transaction, with no cache.
// *rbac.Authorizer is one.
type TxGrantReader interface {
	FeatureGrantedTx(ctx context.Context, tx pgx.Tx, tenantID, projectID int64, feature rbac.Feature) (bool, error)
}

// GrantReader answers a feature grant from the cache of the process. It is
// the first of the two grant reads of a start. *rbac.Authorizer is one.
type GrantReader interface {
	FeatureEnabled(ctx context.Context, tenantID, projectID int64, feature rbac.Feature) (bool, error)
}

// ConnectionSource reads and opens the connections of the manager.
// *ConnectionStore is one; tests use a double.
type ConnectionSource interface {
	// Get returns a live connection of the project, credentials sealed.
	Get(ctx context.Context, projectID, id int64) (*Connection, error)
	// GetForStop returns a connection of the project also when it is
	// deleted, so that a stop can say that it cannot reach the server.
	GetForStop(ctx context.Context, projectID, id int64) (*Connection, error)
	// Open fills the secrets of a connection that Get, GetForStop or the
	// insert of the row returned.
	Open(c *Connection) error
}

// target is where one call goes: a backend and the connection of the call,
// nil for the platform default. name is the backend name that the row
// records.
type target struct {
	backend Backend
	conn    *Connection
	name    string
}

// safe returns the error that a caller may see. For a connection call that is
// a fixed error with a fixed text: the plugin chooses the text of its errors
// and of its answers. The platform default is the operator's own cluster, so
// its text stays.
func (t target) safe(err error) error {
	if t.conn == nil || err == nil {
		return err
	}
	return fixedError(err)
}

// text is the error text of an event row.
func (t target) text(err error) string {
	return t.safe(err).Error()
}

// knownErrors keep their own fixed text on a connection call, so callers can
// still tell them apart.
var knownErrors = []error{
	ErrCapacity, ErrNotFound, ErrUnsupported, ErrLiveAllocationLimit,
	ErrConnectionBusy, ErrConnectionGone, ErrConnectionChanged, ErrDedicatedServersOff, ErrFeatureRevoked,
	ErrPluginNotAllowed, ErrPluginTooOld, ErrCredentialsNotOpened, ErrServerSetKeyOnConnection,
	ErrConfigForOtherTarget, context.DeadlineExceeded, context.Canceled,
}

// fixedError maps an error of a connection call to an error with a fixed
// text: its connection class, a known error, or the plugin class.
func fixedError(err error) error {
	var ce *ConnectionError
	if errors.As(err, &ce) {
		return ce
	}
	for _, known := range knownErrors {
		if errors.Is(err, known) {
			return known
		}
	}
	return ErrConnectionPlugin
}

// DedicatedServersOffText is the fixed text that a tenant sees when the
// dedicated_servers grant of the project is off, at a start and at the
// guard of the API routes.
const DedicatedServersOffText = "Dedicated servers are not enabled for this Account Tenant."

// ConnectionErrorText returns the fixed text and HTTP status that a tenant
// sees for an error of the fleet target: of a connection, of the grant, or of
// a backend that is not there. ok is false for other errors.
func ConnectionErrorText(err error) (text string, status int, ok bool) {
	var ce *ConnectionError
	switch {
	case errors.Is(err, ErrConnectionGone):
		return "the backend of the fleet was deleted", http.StatusConflict, true
	case errors.Is(err, ErrDedicatedServersOff):
		return DedicatedServersOffText, http.StatusForbidden, true
	case errors.Is(err, ErrFeatureRevoked):
		return "This fleet backend is not enabled for this Account Tenant.", http.StatusForbidden, true
	case errors.Is(err, ErrNoPlatformDefault):
		return "the fleet has no backend", http.StatusConflict, true
	case errors.Is(err, ErrServerSetKeyOnConnection):
		return "a fleet on a project connection must not set the namespace or a selector.ggscale.dev/ key", http.StatusConflict, true
	case errors.Is(err, ErrPluginTooOld), errors.Is(err, ErrPluginNotAllowed), errors.Is(err, ErrCredentialsNotOpened):
		return "the fleet backend is not available", http.StatusServiceUnavailable, true
	case errors.As(err, &ce):
		return ce.Error(), http.StatusBadGateway, true
	}
	return "", 0, false
}

// ConnectionWriteText returns the fixed text and HTTP status that a tenant
// sees for an error of a connection write or test: a server that can still
// run, a fleet that uses the connection, the connection limit, a change since
// the read (ErrConnectionStale) or during a start (ErrConnectionChanged), a
// busy connection, the test limit, or a test that did not pass. ok is false
// for other errors; ConnectionErrorText covers the errors of the target.
func ConnectionWriteText(err error) (text string, status int, ok bool) {
	switch {
	case errors.Is(err, ErrConnectionInUse):
		return "A game server on this connection can still run. Stop it first.", http.StatusConflict, true
	case errors.Is(err, ErrConnectionHasFleets):
		return "A fleet uses this connection. Move or delete the fleet first.", http.StatusConflict, true
	case errors.Is(err, ErrConnectionLimit):
		return "This Game Project has the most backend connections that this server allows.", http.StatusConflict, true
	case errors.Is(err, ErrConnectionStale):
		return "Someone changed this connection after you opened it. Open it again and repeat your change.", http.StatusConflict, true
	case errors.Is(err, ErrConnectionChanged):
		return "The backend connection of the fleet changed during the start. Try again.", http.StatusConflict, true
	case errors.Is(err, ErrConnectionBusy):
		return "The backend connection has too many calls in progress. Try again in a moment.", http.StatusServiceUnavailable, true
	case errors.Is(err, ErrConnectionTestLimit):
		return "Too many connection tests. Wait a minute and try again.", http.StatusTooManyRequests, true
	case errors.Is(err, ErrConnectionTestFailed):
		return "The connection test did not pass, so nothing was saved.", http.StatusUnprocessableEntity, true
	}
	return "", 0, false
}

// ConnectionRefusalText returns the fixed text and HTTP status of a
// ConnectionError that the host gave before any plugin call: a value refused
// on the host (a missing secret, an address) is a 422 with the text of the
// error, and ErrConnectionPlugin (for example no live plugin process) is a
// 503, as for a plugin that this server cannot use. ok is false for another
// error. Use it only when no plugin call started: after a call, the error is
// the class of the test.
func ConnectionRefusalText(err error) (text string, status int, ok bool) {
	var ce *ConnectionError
	if !errors.As(err, &ce) {
		return "", 0, false
	}
	if errors.Is(err, ErrConnectionPlugin) {
		text, status, _ = ConnectionErrorText(ErrPluginNotAllowed)
		return text, status, true
	}
	return ce.Error(), http.StatusUnprocessableEntity, true
}

// startTarget is the first read of a start: the cached grants, the backend,
// and for a fleet on a connection the connection row. It returns the
// reference that the insert checks again under the project lock. A fleet on
// a connection never falls back to the platform default.
func (m *Manager) startTarget(ctx context.Context, req AllocationRequest, f *Fleet) (target, *ConnectionRef, error) {
	onConnection := f.ConnectionID != nil
	// Every start needs the fleets of the project. A removal refuses new
	// starts. The cleanup job then stops the servers on a connection
	// (stopRevokedConnections); a server on the platform default keeps
	// running.
	if err := m.checkGrant(ctx, req, rbac.FeatureDedicatedServers); err != nil {
		return target{}, nil, err
	}
	if feature, ok := rbac.BackendFeature(f.Backend); ok {
		if err := m.checkGrant(ctx, req, feature); err != nil {
			return target{}, nil, err
		}
	}
	if !onConnection {
		if m.backend == nil {
			return target{}, nil, ErrNoPlatformDefault
		}
		if !BackendMatches(f.Backend, m.backend.Name()) {
			return target{}, nil, fmt.Errorf("%w: fleet %q wants %q, manager runs %q",
				ErrFleetBackendMismatch, f.Name, f.Backend, m.backend.Name())
		}
		return target{backend: m.backend, name: m.backend.Name()}, nil, nil
	}
	be, ok := m.opts.ProjectBackends[f.Backend]
	if !ok || m.opts.Connections == nil {
		return target{}, nil, fmt.Errorf("%w: %q is not a project plugin of this server", ErrPluginNotAllowed, f.Backend)
	}
	if err := m.checkGrant(ctx, req, rbac.FeatureFleetConnections); err != nil {
		return target{}, nil, err
	}
	if err := servesConnections(be); err != nil {
		return target{}, nil, err
	}
	c, err := m.opts.Connections.Get(ctx, f.ProjectID, *f.ConnectionID)
	if errors.Is(err, ErrConnectionNotFound) {
		return target{}, nil, ErrConnectionGone
	}
	if err != nil {
		return target{}, nil, fmt.Errorf("fleet: read the connection of fleet %q: %w", f.Name, err)
	}
	if err := checkConnection(c, req.TenantID, f); err != nil {
		return target{}, nil, err
	}
	return target{backend: be, name: f.Backend}, &ConnectionRef{ID: c.ID, LockedVersion: c.LockedVersion}, nil
}

// checkGrant is the cached grant read. With no grant reader, the grant is
// off.
func (m *Manager) checkGrant(ctx context.Context, req AllocationRequest, feature rbac.Feature) error {
	if m.opts.Grants == nil {
		return fmt.Errorf("%w: no grant reader for %s", ErrFeatureRevoked, feature)
	}
	enabled, err := m.opts.Grants.FeatureEnabled(ctx, req.TenantID, req.ProjectID, feature)
	if err != nil {
		return fmt.Errorf("fleet: read the %s grant: %w", feature, err)
	}
	if !enabled {
		return featureOff(feature)
	}
	return nil
}

// featureOff is the error of a grant that is off: ErrDedicatedServersOff for
// the game servers of the project, else ErrFeatureRevoked with the feature.
func featureOff(feature rbac.Feature) error {
	if feature == rbac.FeatureDedicatedServers {
		return ErrDedicatedServersOff
	}
	return fmt.Errorf("%w: %s", ErrFeatureRevoked, feature)
}

func servesConnections(be Backend) error {
	cf, ok := be.(ConnectionFielder)
	if !ok {
		return fmt.Errorf("%w: the plugin serves no project connection", ErrPluginNotAllowed)
	}
	if _, err := cf.ConnectionFields(); err != nil {
		return fmt.Errorf("%w: %w", ErrPluginNotAllowed, err)
	}
	return nil
}

// checkConnection checks a connection row against the fleet and the tenant of
// the start: row level security already scopes the read, and this compares
// the tenant and the project again. The sealed config of the fleet must have
// been opened for this connection with these settings: the first read and
// the second read of a start both check it, so a value opened for an old
// address never goes to a new one.
func checkConnection(c *Connection, tenantID int64, f *Fleet) error {
	switch {
	case c == nil, c.DeletedAt != nil, c.TenantID != tenantID, c.ProjectID != f.ProjectID:
		return ErrConnectionGone
	case "plugin:"+c.Plugin != f.Backend:
		return fmt.Errorf("%w: the connection of fleet %q is of another plugin", ErrFleetBackendMismatch, f.Name)
	case ConfigIsSecret(f.Backend) && len(f.Config) > 0 && f.sealTarget != connectionSealTarget(c.ID, c.Settings):
		return ErrConfigForOtherTarget
	}
	return checkConnectionConfig(f.Config)
}

// stopTarget is where a stop of a row goes: the connection of the row, never
// the connection of the fleet now. It checks no grant: a stop must work
// after a grant removal. A row on a deleted connection cannot be stopped with
// its credentials; that is an error, and no call goes to the platform
// default.
func (m *Manager) stopTarget(ctx context.Context, a *Allocation) (target, error) {
	if a.ConnectionID == nil {
		if m.backend == nil || a.Backend != m.backend.Name() {
			return target{}, fmt.Errorf("%w: allocation %d is of %q, manager runs %q", ErrDefaultBackendNotRun, a.ID, a.Backend, m.defaultName())
		}
		return target{backend: m.backend, name: m.backend.Name()}, nil
	}
	be, ok := m.opts.ProjectBackends[a.Backend]
	if !ok || m.opts.Connections == nil {
		return target{}, fmt.Errorf("%w: allocation %d is of %q on a project connection", ErrProjectPluginNotServed, a.ID, a.Backend)
	}
	c, err := m.opts.Connections.GetForStop(ctx, a.ProjectID, *a.ConnectionID)
	if errors.Is(err, ErrConnectionNotFound) {
		return target{}, goneForStop(a, err)
	}
	if err != nil {
		return target{}, fmt.Errorf("fleet: read the connection of allocation %d: %w", a.ID, err)
	}
	if c.TenantID != a.TenantID || c.ProjectID != a.ProjectID {
		return target{}, goneForStop(a, ErrConnectionNotFound)
	}
	// The credentials of the connection go only to the plugin that started
	// the row.
	if "plugin:"+c.Plugin != a.Backend {
		return target{}, fmt.Errorf("%w: allocation %d", ErrConnectionPluginChanged, a.ID)
	}
	if err := m.opts.Connections.Open(c); err != nil {
		if errors.Is(err, ErrConnectionDeleted) {
			return target{}, goneForStop(a, err)
		}
		return target{}, fmt.Errorf("fleet: open the connection of allocation %d: %w", a.ID, err)
	}
	return target{backend: be, conn: c, name: a.Backend}, nil
}

// goneForStop says loudly that a server cannot be stopped: its row stays, and
// an operator must stop the server in the cluster.
func goneForStop(a *Allocation, cause error) error {
	slog.Error("fleet: a server on a deleted connection cannot be stopped; the row stays",
		"allocation_id", int64(a.ID), "connection_id", *a.ConnectionID, "project_id", a.ProjectID)
	return fmt.Errorf("%w: allocation %d cannot be stopped: %w", ErrStopConnectionDeleted, a.ID, cause)
}

func (m *Manager) defaultName() string {
	if m.backend == nil {
		return ""
	}
	return m.backend.Name()
}

// timed runs one plugin call with the call timeout of a connection, or the
// shorter limit of a call of the cleanup job (WithJobCall).
func (m *Manager) timed(ctx context.Context, t target, call func(ctx context.Context) error) error {
	base := m.opts.ConnectionCallTimeout
	if t.conn == nil {
		base = 0
	}
	timeout := pluginCallTimeout(ctx, base)
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return noted(ctx, t.backend, call)
}

// limited runs one plugin call of a stop: it waits for a call slot of the
// connection (until ctx ends), then runs it with the call timeout. The
// platform default has no call slots and no call timeout of its own; its
// call is recorded all the same.
func (m *Manager) limited(ctx context.Context, t target, call func(ctx context.Context) error) error {
	if t.conn == nil {
		return noted(ctx, t.backend, call)
	}
	release, err := m.limiter.acquire(ctx, t.conn.ID)
	if err != nil {
		return err
	}
	defer release()
	return m.timed(ctx, t, call)
}

// connLimiter limits the plugin calls on each connection on this host, so a
// slow cluster of one tenant holds only its own calls.
type connLimiter struct {
	max   int
	mu    sync.Mutex
	slots map[int64]*connSlots
}

// connSlots are the call slots of one connection. users counts the calls
// that hold or wait for a slot; the entry goes when it is 0, so the map
// keeps only the connections in use.
type connSlots struct {
	ch    chan struct{}
	users int
}

func newConnLimiter(maxCalls int) *connLimiter {
	return &connLimiter{max: maxCalls, slots: map[int64]*connSlots{}}
}

func (l *connLimiter) take(id int64) *connSlots {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.slots[id]
	if !ok {
		s = &connSlots{ch: make(chan struct{}, l.max)}
		l.slots[id] = s
	}
	s.users++
	return s
}

func (l *connLimiter) drop(id int64, s *connSlots) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s.users--
	if s.users == 0 {
		delete(l.slots, id)
	}
}

func (l *connLimiter) releaser(id int64, s *connSlots) func() {
	return func() {
		<-s.ch
		l.drop(id, s)
	}
}

// tryAcquire takes a slot of the connection at once or reports false.
func (l *connLimiter) tryAcquire(id int64) (release func(), ok bool) {
	if l.max <= 0 {
		return func() {}, true
	}
	s := l.take(id)
	select {
	case s.ch <- struct{}{}:
		return l.releaser(id, s), true
	default:
		l.drop(id, s)
		return nil, false
	}
}

// acquire waits for a slot of the connection until ctx ends.
func (l *connLimiter) acquire(ctx context.Context, id int64) (release func(), err error) {
	if l.max <= 0 {
		return func() {}, nil
	}
	s := l.take(id)
	select {
	case s.ch <- struct{}{}:
		return l.releaser(id, s), nil
	case <-ctx.Done():
		l.drop(id, s)
		return nil, fmt.Errorf("%w: %w", ErrConnectionBusy, ctx.Err())
	}
}
