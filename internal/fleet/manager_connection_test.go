package fleet_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
	"github.com/automoto/gg-scale/internal/rbac"
)

const (
	conMarker  = "tok-MGRMARKER-7d1e"
	textMarker = "plugin-text-MGRMARKER-55b0"
)

// connCall is one call that reached a backend: the call, the connection id
// (0 for the platform default), the connection version and the token.
type connCall struct {
	call    string
	connID  int64
	version int64
	token   string
}

// connBackend is a plugin backend that serves project connections and
// records the connection of each call.
type connBackend struct {
	mu        sync.Mutex
	name      string
	calls     []connCall
	fieldsErr error
	// fields replaces the field list of the plugin, as after an update.
	fields []fleet.ConnectionField
	// allocate answers a start; nil answers a ready server.
	allocate func(ctx context.Context, conn *fleet.Connection) (*fleet.Allocation, error)
	stopErr  error
	// list is the answer of a server list.
	list []fleet.RunningServer
	// updates are sent on a watch; watchOpen keeps the stream open until
	// its context ends.
	updates   []fleet.StatusUpdate
	watchOpen bool
	// cleanupErr is the answer of a label cleanup.
	cleanupErr error
	// onStop sees the context of each stop.
	onStop func(ctx context.Context)
}

func (b *connBackend) callNames() []string {
	var out []string
	for _, c := range b.recorded() {
		out = append(out, c.call)
	}
	return out
}

func (b *connBackend) record(call string, conn *fleet.Connection) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := connCall{call: call}
	if conn != nil {
		c.connID, c.version, c.token = conn.ID, conn.Version, conn.Secrets["token"]
	}
	b.calls = append(b.calls, c)
}

func (b *connBackend) recorded() []connCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]connCall(nil), b.calls...)
}

func (b *connBackend) Name() string { return b.name }

func (b *connBackend) Allocate(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationRequest) (*fleet.Allocation, error) {
	b.record("allocate", conn)
	if b.allocate != nil {
		return b.allocate(ctx, conn)
	}
	return &fleet.Allocation{BackendRef: "ns/gs-1", Address: "203.0.113.9:7777", Status: fleet.StatusReady}, nil
}

func (b *connBackend) Deallocate(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, _ string) error {
	b.record("deallocate", conn)
	if b.onStop != nil {
		b.onStop(ctx)
	}
	return b.stopErr
}

func (b *connBackend) Status(_ context.Context, conn *fleet.Connection, _ fleet.AllocationID, _ string) (fleet.Status, error) {
	b.record("status", conn)
	return fleet.StatusReady, nil
}

func (b *connBackend) Watch(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, _ string) (<-chan fleet.StatusUpdate, error) {
	b.record("watch", conn)
	ch := make(chan fleet.StatusUpdate, len(b.updates))
	for _, u := range b.updates {
		ch <- u
	}
	if !b.watchOpen {
		close(ch)
		return ch, nil
	}
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func (b *connBackend) HealthCheck(_ context.Context, conn *fleet.Connection) error {
	b.record("health", conn)
	return nil
}

func (b *connBackend) CleanupResolution(_ context.Context, conn *fleet.Connection, _ int64, _ string, _ map[string]string) error {
	b.record("cleanup", conn)
	return b.cleanupErr
}

func (b *connBackend) ListServers(_ context.Context, conn *fleet.Connection) ([]fleet.RunningServer, error) {
	b.record("list", conn)
	return b.list, nil
}

func (b *connBackend) ConnectionFields() ([]fleet.ConnectionField, error) {
	if b.fieldsErr != nil {
		return nil, b.fieldsErr
	}
	if b.fields != nil {
		return b.fields, nil
	}
	return []fleet.ConnectionField{{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true}}, nil
}

// A plugin update that changes the type of a stored key, or adds a required
// secret, makes the plugin client refuse every call on the connection, the
// stop included: such a row is a candidate of the operator release with its
// own reason.
func TestUnstoppable_should_name_a_connection_whose_fields_changed(t *testing.T) {
	cases := map[string][]fleet.ConnectionField{
		"a secret is now a plain field": {{Key: "token", Type: fleet.FieldText, Required: true}},
		"a new required secret": {
			{Key: "token", Type: fleet.FieldSecret, Required: true},
			{Key: "region_key", Type: fleet.FieldSecret, Required: true},
		},
	}
	for name, fields := range cases {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			mgr := w.manager()
			id := startOnConnection(t, w, mgr, nil)
			w.backend.fields = fields
			a, err := w.store.Get(t.Context(), id)
			require.NoError(t, err)

			reason, err := fleet.UnstoppableForTest(t.Context(), mgr, a)

			assert.Equal(t, []any{nil, fleet.ReasonConnectionFieldsChanged}, []any{err, reason})
		})
	}
}

// A plugin that cannot serve a project connection now gets no call with it,
// the stop included, and the stop never reaches the plugin, so the job never
// counts it: such a row has its own reason.
func TestUnstoppable_should_name_a_plugin_that_cannot_serve_the_connection(t *testing.T) {
	cases := map[string]error{
		"plugin too old":            fleet.ErrPluginTooOld,
		"field list refused":        fleetplugin.ErrCannotServeConnections,
		"no label search in plugin": fmt.Errorf("fleet plugin: no label search: %w", fleet.ErrPluginNotAllowed),
	}
	for name, fieldsErr := range cases {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			mgr := w.manager()
			id := startOnConnection(t, w, mgr, nil)
			w.backend.fieldsErr = fieldsErr
			a, err := w.store.Get(t.Context(), id)
			require.NoError(t, err)

			reason, err := fleet.UnstoppableForTest(t.Context(), mgr, a)

			assert.Equal(t, []any{nil, fleet.ReasonPluginCannotServe}, []any{err, reason})
		})
	}
}

func TestUnstoppable_should_return_another_error_of_the_field_list(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.backend.fieldsErr = errors.New("read failed")
	a, err := w.store.Get(t.Context(), id)
	require.NoError(t, err)

	_, err = fleet.UnstoppableForTest(t.Context(), mgr, a)

	assert.Error(t, err)
}

func TestUnstoppable_should_leave_a_connection_whose_fields_fit(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	a, err := w.store.Get(t.Context(), id)
	require.NoError(t, err)

	reason, err := fleet.UnstoppableForTest(t.Context(), mgr, a)

	assert.Equal(t, []any{nil, fleet.ReleaseReason("")}, []any{err, reason})
}

// fakeConnections is the connection source of the manager.
type fakeConnections struct {
	mu      sync.Mutex
	rows    map[int64]*fleet.Connection
	secrets map[int64]fleet.Secrets
	openErr error
	// forStop is the row that GetForStop returns for each id, as a reader
	// without the filters of the query could.
	forStop *fleet.Connection
}

func (f *fakeConnections) row(id int64) (*fleet.Connection, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.rows[id]
	if !ok {
		return nil, false
	}
	cp := *c
	return &cp, true
}

func (f *fakeConnections) Get(_ context.Context, projectID, id int64) (*fleet.Connection, error) {
	c, ok := f.row(id)
	if !ok || c.ProjectID != projectID || c.DeletedAt != nil {
		return nil, fleet.ErrConnectionNotFound
	}
	return c, nil
}

func (f *fakeConnections) GetForStop(_ context.Context, projectID, id int64) (*fleet.Connection, error) {
	if f.forStop != nil {
		cp := *f.forStop
		return &cp, nil
	}
	c, ok := f.row(id)
	if !ok || c.ProjectID != projectID {
		return nil, fleet.ErrConnectionNotFound
	}
	return c, nil
}

func (f *fakeConnections) Open(c *fleet.Connection) error {
	if c.DeletedAt != nil {
		return fleet.ErrConnectionDeleted
	}
	if f.openErr != nil {
		return f.openErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c.Secrets = f.secrets[c.ID]
	return nil
}

func (f *fakeConnections) update(id int64, change func(c *fleet.Connection)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f.rows[id])
}

// fakeGrants answers the cached grant read.
type fakeGrants struct {
	mu  sync.Mutex
	off map[rbac.Feature]bool
}

func (g *fakeGrants) FeatureEnabled(_ context.Context, _, _ int64, feature rbac.Feature) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.off[feature], nil
}

// connWorld is a project (tenant 1, project 2) with a platform default fleet
// (id 1) and fleets on connection 7 (id 2) and connection 8 (id 3), all on
// one plugin that is the platform default and a project plugin.
type connWorld struct {
	store   *fakeStore
	fleets  *fakeFleetStore
	backend *connBackend
	conns   *fakeConnections
	grants  *fakeGrants
	opts    fleet.ManagerOptions
	// revoked makes the second grant read of the insert say off.
	revoked bool
}

const (
	defaultFleetID = 1
	connFleetID    = 2
	otherFleetID   = 3
)

func newConnWorld() *connWorld {
	w := &connWorld{
		store:   newFakeStore(),
		fleets:  newFakeFleetStore(),
		backend: &connBackend{name: "plugin:agones"},
		conns: &fakeConnections{
			rows: map[int64]*fleet.Connection{
				7: {ID: 7, Version: 1, LockedVersion: 1, TenantID: 1, ProjectID: 2, Plugin: "agones", Settings: map[string]string{"api_url": "https://k8s-7.example.com"}},
				8: {ID: 8, Version: 1, LockedVersion: 1, TenantID: 1, ProjectID: 2, Plugin: "agones", Settings: map[string]string{"api_url": "https://k8s-8.example.com"}},
			},
			secrets: map[int64]fleet.Secrets{7: {"token": conMarker + "-7"}, 8: {"token": conMarker + "-8"}},
		},
		grants: &fakeGrants{off: map[rbac.Feature]bool{}},
	}
	w.fleets.seed(2, "default", "plugin:agones", map[string]string{})
	w.fleets.seed(2, "on-7", "plugin:agones", map[string]string{}).ConnectionID = ptr(int64(7))
	w.fleets.seed(2, "on-8", "plugin:agones", map[string]string{}).ConnectionID = ptr(int64(8))
	// The second read of the insert, as the Postgres store does it.
	w.store.recheck = func(ref fleet.ConnectionRef) (*fleet.Connection, error) {
		c, ok := w.conns.row(ref.ID)
		switch {
		case !ok || c.DeletedAt != nil:
			return nil, fleet.ErrConnectionGone
		case c.LockedVersion != ref.LockedVersion:
			return nil, fleet.ErrConnectionChanged
		case w.revoked:
			return nil, fleet.ErrFeatureRevoked
		}
		return c, nil
	}
	w.opts = fleet.ManagerOptions{
		Clock:                      zeroClock,
		ProjectBackends:            map[string]fleet.Backend{"plugin:agones": w.backend},
		Connections:                w.conns,
		Grants:                     w.grants,
		ConnectionCallTimeout:      5 * time.Second,
		MaxConnectionCallsInFlight: 2,
	}
	return w
}

func ptr[T any](v T) *T { return &v }

func (w *connWorld) manager() *fleet.Manager {
	return fleet.NewManager(w.store, w.fleets, w.backend, w.opts)
}

func connReq(fleetID int64) fleet.AllocationRequest {
	return fleet.AllocationRequest{TenantID: 1, ProjectID: 2, FleetID: fleetID, Region: "local"}
}

func TestAllocate_should_send_the_connection_of_the_fleet(t *testing.T) {
	w := newConnWorld()

	alloc, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

	require.NoError(t, err)
	stored, err := w.store.Get(t.Context(), alloc.ID)
	require.NoError(t, err)
	assert.Equal(t,
		[]any{[]connCall{{call: "allocate", connID: 7, version: 1, token: conMarker + "-7"}}, ptr(int64(7))},
		[]any{w.backend.recorded(), stored.ConnectionID})
}

func TestAllocate_on_the_platform_default_should_send_no_connection(t *testing.T) {
	w := newConnWorld()

	_, err := w.manager().Allocate(t.Context(), connReq(defaultFleetID))

	require.NoError(t, err)
	assert.Equal(t, []connCall{{call: "allocate"}}, w.backend.recorded())
}

// The start uses the row that the insert read again under the lock, never
// the row of the first read.
func TestAllocate_should_use_the_row_of_the_second_read(t *testing.T) {
	w := newConnWorld()
	first := w.store.recheck
	w.store.recheck = func(ref fleet.ConnectionRef) (*fleet.Connection, error) {
		w.conns.update(7, func(c *fleet.Connection) { c.Version = 2 })
		return first(ref)
	}

	_, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

	require.NoError(t, err)
	assert.Equal(t, int64(2), w.backend.recorded()[0].version)
}

// Each case refuses the start before any plugin call, and never falls back
// to the platform default.
func TestAllocate_on_a_connection_should_refuse_before_any_plugin_call(t *testing.T) {
	plainBackend := &fakeBackend{name: "plugin:agones"}
	tests := []struct {
		name    string
		arrange func(w *connWorld)
		want    error
	}{
		{"connection deleted before the first read", func(w *connWorld) {
			w.conns.update(7, func(c *fleet.Connection) { c.DeletedAt = ptr(time.Now()) })
		}, fleet.ErrConnectionGone},
		{"connection of another project", func(w *connWorld) {
			w.conns.update(7, func(c *fleet.Connection) { c.ProjectID = 3 })
		}, fleet.ErrConnectionGone},
		{"connection of another tenant", func(w *connWorld) {
			w.conns.update(7, func(c *fleet.Connection) { c.TenantID = 9 })
		}, fleet.ErrConnectionGone},
		{"connection of another plugin", func(w *connWorld) {
			w.conns.update(7, func(c *fleet.Connection) { c.Plugin = "other" })
		}, fleet.ErrFleetBackendMismatch},
		{"fleet config sets the namespace", func(w *connWorld) {
			w.fleets.byID[connFleetID].Config["namespace"] = "kube-system"
		}, fleet.ErrServerSetKeyOnConnection},
		{"fleet config sets a server selector", func(w *connWorld) {
			w.fleets.byID[connFleetID].Config["selector.ggscale.dev/project"] = "3"
		}, fleet.ErrServerSetKeyOnConnection},
		{"plugin too old", func(w *connWorld) { w.backend.fieldsErr = fleet.ErrPluginTooOld }, fleet.ErrPluginTooOld},
		{"plugin with no field list", func(w *connWorld) { w.backend.fieldsErr = errors.New("no fields") }, fleet.ErrPluginNotAllowed},
		{"backend that serves no connection", func(w *connWorld) {
			w.opts.ProjectBackends = map[string]fleet.Backend{"plugin:agones": plainBackend}
		}, fleet.ErrPluginNotAllowed},
		{"allow-list empty", func(w *connWorld) { w.opts.ProjectBackends = nil }, fleet.ErrPluginNotAllowed},
		{"no connection store", func(w *connWorld) { w.opts.Connections = nil }, fleet.ErrPluginNotAllowed},
		{"grant off in the cache", func(w *connWorld) { w.grants.off[rbac.FeatureFleetConnections] = true }, fleet.ErrFeatureRevoked},
		{"backend grant off", func(w *connWorld) { w.grants.off[rbac.FeatureFleetPluginBackend] = true }, fleet.ErrFeatureRevoked},
		{"no grant reader", func(w *connWorld) { w.opts.Grants = nil }, fleet.ErrFeatureRevoked},
		{"connection deleted between the reads", func(w *connWorld) {
			first := w.store.recheck
			w.store.recheck = func(ref fleet.ConnectionRef) (*fleet.Connection, error) {
				w.conns.update(7, func(c *fleet.Connection) { c.DeletedAt = ptr(time.Now()) })
				return first(ref)
			}
		}, fleet.ErrConnectionGone},
		{"locked field changed between the reads", func(w *connWorld) {
			first := w.store.recheck
			w.store.recheck = func(ref fleet.ConnectionRef) (*fleet.Connection, error) {
				w.conns.update(7, func(c *fleet.Connection) { c.LockedVersion = 2 })
				return first(ref)
			}
		}, fleet.ErrConnectionChanged},
		{"grant removed between the reads", func(w *connWorld) { w.revoked = true }, fleet.ErrFeatureRevoked},
		{"credentials that do not open", func(w *connWorld) { w.conns.openErr = fleet.ErrCredentialsNotOpened }, fleet.ErrCredentialsNotOpened},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			w := newConnWorld()
			tt.arrange(w)

			// Act
			_, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

			// Assert
			assert.ErrorIs(t, err, tt.want)
			assert.Empty(t, w.backend.recorded(), "a call reached the connection backend")
			assert.Zero(t, plainBackend.allocateCalls, "a call reached the platform default")
			assert.Zero(t, w.store.countLive(2), "a row was written")
		})
	}
}

// The matchmaker, the parties and the API all start through Allocate, so
// the backend grant is checked there for each of them.
func TestAllocate_should_refuse_a_platform_default_fleet_when_the_backend_grant_is_off(t *testing.T) {
	w := newConnWorld()
	w.grants.off[rbac.FeatureFleetPluginBackend] = true

	_, err := w.manager().Allocate(t.Context(), connReq(defaultFleetID))

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrFeatureRevoked), len(w.backend.recorded())})
}

// The removal of dedicated_servers refuses each new start, on the platform
// default and on a connection, before any plugin call.
func TestAllocate_should_refuse_each_target_when_the_dedicated_servers_grant_is_off(t *testing.T) {
	for name, fleetID := range map[string]int64{"platform default": defaultFleetID, "connection": connFleetID} {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			w.grants.off[rbac.FeatureDedicatedServers] = true

			_, err := w.manager().Allocate(t.Context(), connReq(fleetID))

			assert.Equal(t, []any{true, 0, int64(0)}, []any{errors.Is(err, fleet.ErrFeatureRevoked), len(w.backend.recorded()), w.store.countLive(2)})
		})
	}
}

// The refusal for the dedicated_servers grant has its own fixed text, not the
// text of a fleet backend grant, and stays a refused feature (403).
func TestAllocate_should_give_its_own_text_when_the_dedicated_servers_grant_is_off(t *testing.T) {
	w := newConnWorld()
	w.grants.off[rbac.FeatureDedicatedServers] = true

	_, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

	text, status, ok := fleet.ConnectionErrorText(err)
	assert.Equal(t, []any{"Dedicated servers are not enabled for this Account Tenant.", http.StatusForbidden, true, true},
		[]any{text, status, ok, errors.Is(err, fleet.ErrFeatureRevoked)})
}

// A server with no grant reader refuses every backend that needs a grant,
// also on the platform default.
func TestAllocate_should_refuse_a_platform_default_fleet_with_no_grant_reader(t *testing.T) {
	w := newConnWorld()
	w.opts.Grants = nil

	_, err := w.manager().Allocate(t.Context(), connReq(defaultFleetID))

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrFeatureRevoked), len(w.backend.recorded())})
}

func TestAllocate_with_no_platform_default_should_refuse_a_fleet_without_a_connection(t *testing.T) {
	w := newConnWorld()

	_, err := fleet.NewManager(w.store, w.fleets, nil, w.opts).Allocate(t.Context(), connReq(defaultFleetID))

	assert.ErrorIs(t, err, fleet.ErrNoPlatformDefault)
}

func TestAllocate_with_no_platform_default_should_start_on_a_connection(t *testing.T) {
	w := newConnWorld()

	_, err := fleet.NewManager(w.store, w.fleets, nil, w.opts).Allocate(t.Context(), connReq(connFleetID))

	assert.NoError(t, err)
}

// A failed connection call is never tried again on the platform default.
func TestAllocate_should_not_fall_back_to_the_platform_default_after_a_failed_connection_call(t *testing.T) {
	w := newConnWorld()
	w.opts.Retries = 2
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return nil, fleet.ErrConnectionCredentials
	}

	_, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

	nilCalls := 0
	for _, c := range w.backend.recorded() {
		if c.connID == 0 {
			nilCalls++
		}
	}
	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionCredentials), nilCalls})
}

// For a connection call, the event rows and the error get only the fixed
// class text: a plugin chooses the text of its errors and its answers.
func TestAllocate_on_a_connection_should_keep_the_plugin_text_out_of_the_events_and_the_error(t *testing.T) {
	tests := map[string]func(w *connWorld){
		"plugin error text": func(w *connWorld) {
			w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
				return nil, errors.New("the cluster said " + textMarker)
			}
		},
		"answer that is not usable": func(w *connWorld) {
			w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
				return &fleet.Allocation{BackendRef: "ref-" + textMarker, Address: textMarker, Status: fleet.StatusPending}, nil
			}
		},
		"failed stop of an answer that is not usable": func(w *connWorld) {
			w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
				return &fleet.Allocation{BackendRef: "ref-" + textMarker, Status: fleet.StatusPending}, nil
			}
			w.backend.stopErr = errors.New("stop said " + textMarker)
		},
		"failed mark ready": func(w *connWorld) {
			w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
				return &fleet.Allocation{BackendRef: "ref-" + textMarker, Address: "203.0.113.9:7777", Status: fleet.StatusReady}, nil
			}
			w.store.markReadyErr = errors.New("database down")
			w.backend.stopErr = errors.New("stop said " + textMarker)
		},
	}
	for name, arrange := range tests {
		t.Run(name, func(t *testing.T) {
			// Arrange
			w := newConnWorld()
			arrange(w)

			// Act
			_, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

			// Assert
			require.Error(t, err)
			texts := []string{err.Error()}
			for _, e := range w.store.events {
				texts = append(texts, e.ErrMessage, e.Address)
			}
			assert.NotContains(t, strings.Join(texts, "\n"), textMarker)
		})
	}
}

// The platform default is the operator's own cluster: its text stays.
func TestAllocate_on_the_platform_default_should_keep_the_backend_text(t *testing.T) {
	w := newConnWorld()
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return nil, errors.New("the cluster said " + textMarker)
	}

	_, err := w.manager().Allocate(t.Context(), connReq(defaultFleetID))

	assert.ErrorContains(t, err, textMarker)
}

// blockingStarts makes each start on connection 7 wait until release is
// closed, and says on started when it waits.
func blockingStarts(w *connWorld) (started chan struct{}, release chan struct{}) {
	started, release = make(chan struct{}, 8), make(chan struct{})
	w.backend.allocate = func(ctx context.Context, conn *fleet.Connection) (*fleet.Allocation, error) {
		if conn != nil && conn.ID == 7 {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &fleet.Allocation{BackendRef: "ns/gs-1", Address: "203.0.113.9:7777", Status: fleet.StatusReady}, nil
	}
	return started, release
}

// One slow cluster holds only the calls of its own connection: a start on it
// fails at once when its calls are all in progress, and the starts of another
// connection and of the platform default go on.
func TestAllocate_should_keep_a_slow_connection_from_holding_the_others(t *testing.T) {
	// Arrange
	w := newConnWorld()
	w.opts.MaxConnectionCallsInFlight = 1
	started, release := blockingStarts(w)
	mgr := w.manager()
	first := make(chan error, 1)
	go func() {
		_, err := mgr.Allocate(context.Background(), connReq(connFleetID))
		first <- err
	}()
	<-started

	// Act
	_, busyErr := mgr.Allocate(t.Context(), connReq(connFleetID))
	_, otherErr := mgr.Allocate(t.Context(), connReq(otherFleetID))
	_, defaultErr := mgr.Allocate(t.Context(), connReq(defaultFleetID))
	close(release)

	// Assert
	assert.ErrorIs(t, busyErr, fleet.ErrConnectionBusy)
	assert.NoError(t, otherErr, "a start on another connection")
	assert.NoError(t, defaultErr, "a start on the platform default")
	assert.NoError(t, <-first, "the first start")
}

func TestAllocate_should_end_a_connection_call_at_the_call_timeout(t *testing.T) {
	w := newConnWorld()
	w.opts.ConnectionCallTimeout = 50 * time.Millisecond
	blockingStarts(w)
	done := make(chan error, 1)

	go func() {
		_, err := w.manager().Allocate(context.Background(), connReq(connFleetID))
		done <- err
	}()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not end at the call timeout")
	}
}

// startOnConnection starts a server on connection 7 and returns its row.
func startOnConnection(t *testing.T, w *connWorld, mgr *fleet.Manager, labels map[string]string) fleet.AllocationID {
	t.Helper()
	req := connReq(connFleetID)
	req.Labels = labels
	alloc, err := mgr.Allocate(t.Context(), req)
	require.NoError(t, err)
	w.backend.mu.Lock()
	w.backend.calls = nil
	w.backend.mu.Unlock()
	return alloc.ID
}

func TestDeallocate_should_stop_on_the_connection_of_the_row_after_the_fleet_moved(t *testing.T) {
	// Arrange
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, map[string]string{fleet.ResolutionLabel: "mm_moved"})
	f, err := w.fleets.GetByID(t.Context(), connFleetID)
	require.NoError(t, err)
	f.ConnectionID = ptr(int64(8))

	// Act
	err = mgr.Deallocate(t.Context(), id)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, []connCall{
		{call: "deallocate", connID: 7, version: 1, token: conMarker + "-7"},
		{call: "cleanup", connID: 7, version: 1, token: conMarker + "-7"},
	}, w.backend.recorded())
}

// The label search of a row on a connection asks that connection and reads
// no fleet: here the fleet is gone.
func TestStopByLabel_should_search_the_connection_of_the_row(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, map[string]string{fleet.ResolutionLabel: "mm_label"})
	w.store.allocations[id].BackendRef = ""
	delete(w.fleets.byID, connFleetID)

	err := mgr.Deallocate(t.Context(), id)

	require.NoError(t, err)
	assert.Equal(t, []connCall{{call: "cleanup", connID: 7, version: 1, token: conMarker + "-7"}}, w.backend.recorded())
}

// A server on a deleted connection cannot be stopped with its credentials.
// The stop fails, the row stays, and no call goes to the platform default.
func TestDeallocate_should_refuse_a_row_whose_connection_is_deleted(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.conns.update(7, func(c *fleet.Connection) { c.DeletedAt = ptr(time.Now()) })

	err := mgr.Deallocate(t.Context(), id)

	stored, getErr := w.store.Get(t.Context(), id)
	require.NoError(t, getErr)
	assert.ErrorIs(t, err, fleet.ErrConnectionGone)
	assert.Empty(t, w.backend.recorded(), "a stop call went out")
	assert.Equal(t, fleet.StatusReady, stored.Status, "the row was released")
}

// A stop must work after a grant removal.
func TestDeallocate_should_not_check_a_grant(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.grants.off[rbac.FeatureFleetConnections] = true
	w.grants.off[rbac.FeatureFleetPluginBackend] = true

	err := mgr.Deallocate(t.Context(), id)

	assert.NoError(t, err)
}

func TestDeallocate_of_a_connection_row_should_refuse_when_its_plugin_does_not_run(t *testing.T) {
	w := newConnWorld()
	id := startOnConnection(t, w, w.manager(), nil)
	w.opts.ProjectBackends = nil

	err := w.manager().Deallocate(t.Context(), id)

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrStartedByOtherBackend), len(w.backend.recorded())})
}

// The plugin answered a start but did not use the connection: the server can
// run on another cluster. The row never becomes ready, keeps the reference
// for an operator, and no more call goes out for it.
func TestAllocate_should_stop_after_an_answer_that_did_not_use_the_connection(t *testing.T) {
	// Arrange
	w := newConnWorld()
	w.opts.Retries = 3
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "ns/elsewhere-1", Address: "203.0.113.9:7777"}, fleet.ErrConnectionNotUsed
	}

	// Act
	_, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

	// Assert
	require.Len(t, w.store.markFailedIDs, 1)
	row, getErr := w.store.Get(t.Context(), w.store.markFailedIDs[0])
	require.NoError(t, getErr)
	assert.ErrorIs(t, err, fleet.ErrConnectionPlugin)
	assert.Equal(t, []connCall{{call: "allocate", connID: 7, version: 1, token: conMarker + "-7"}}, w.backend.recorded(), "only one call, with no retry or cleanup")
	assert.Equal(t, fleet.StatusFailed, row.Status)
	assert.Equal(t, "ns/elsewhere-1", row.BackendRef, "the reference is kept for an operator")
	assert.True(t, w.store.markFailedMayRun, "the row is kept unreleased")
}

func TestDeallocate_should_keep_the_row_when_the_plugin_did_not_use_the_connection(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.backend.stopErr = fleet.ErrConnectionNotUsed

	err := mgr.Deallocate(t.Context(), id)

	row, getErr := w.store.Get(t.Context(), id)
	require.NoError(t, getErr)
	// Not released: failed and marked, so a platform operator ends it.
	assert.Equal(t, []any{true, fleet.StatusFailed, "true"}, []any{errors.Is(err, fleet.ErrConnectionPlugin), row.Status, row.Metadata[fleet.ConnectionNotUsedLabel]})
}

func TestWatch_should_use_the_connection_of_the_row(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	f, err := w.fleets.GetByID(t.Context(), connFleetID)
	require.NoError(t, err)
	f.ConnectionID = ptr(int64(8))

	_, err = mgr.Watch(t.Context(), id)

	require.NoError(t, err)
	assert.Equal(t, []connCall{{call: "watch", connID: 7, version: 1, token: conMarker + "-7"}}, w.backend.recorded())
}

// The row of a start that the plugin did not run on its connection carries a
// mark, so the cleanup job and the stop after a grant removal leave it.
func TestAllocate_should_mark_the_row_of_an_answer_that_did_not_use_the_connection(t *testing.T) {
	w := newConnWorld()
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "ns/elsewhere-1"}, fleet.ErrConnectionNotUsed
	}

	_, _ = w.manager().Allocate(t.Context(), connReq(connFleetID))

	require.Len(t, w.store.markFailedIDs, 1)
	row, err := w.store.Get(t.Context(), w.store.markFailedIDs[0])
	require.NoError(t, err)
	assert.Equal(t, "true", row.Metadata[fleet.ConnectionNotUsedLabel])
}

// No stop goes out for a marked row: its reference can name a server of
// another cluster.
func TestDeallocate_should_send_no_call_for_a_row_that_did_not_use_its_connection(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.store.setLabel(id, fleet.ConnectionNotUsedLabel, "true")

	err := mgr.Deallocate(t.Context(), id)

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrRowNotStoppable), len(w.backend.recorded())})
}

func TestServerStatus_should_ask_on_the_connection_of_the_row(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)

	_, err := mgr.ServerStatus(t.Context(), id)

	require.NoError(t, err)
	assert.Equal(t, []connCall{{call: "status", connID: 7, version: 1, token: conMarker + "-7"}}, w.backend.recorded())
}

func TestStopRowServer_should_stop_on_the_connection_of_the_row(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)

	err := mgr.StopRowServer(t.Context(), id, "ns/gs-1")

	require.NoError(t, err)
	assert.Equal(t, []connCall{{call: "deallocate", connID: 7, version: 1, token: conMarker + "-7"}}, w.backend.recorded())
}

func TestConnectionServers_should_list_on_the_connection(t *testing.T) {
	w := newConnWorld()

	_, err := w.manager().ConnectionServers(t.Context(), 2, 8)

	require.NoError(t, err)
	assert.Equal(t, []connCall{{call: "list", connID: 8, version: 1, token: conMarker + "-8"}}, w.backend.recorded())
}

// The query of the stop filters on the project, and row level security on
// the tenant; the host compares both again, and the plugin of the
// connection with the backend of the row, so a changed row never sends its
// credentials elsewhere.
func TestDeallocate_should_refuse_a_connection_row_that_does_not_match_the_allocation(t *testing.T) {
	cases := map[string]func(c *fleet.Connection){
		"another tenant":  func(c *fleet.Connection) { c.TenantID = 99 },
		"another project": func(c *fleet.Connection) { c.ProjectID = 99 },
		"another plugin":  func(c *fleet.Connection) { c.Plugin = "other" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			mgr := w.manager()
			id := startOnConnection(t, w, mgr, nil)
			row, _ := w.conns.row(7)
			change(row)
			w.conns.forStop = row

			err := mgr.Deallocate(t.Context(), id)

			assert.Equal(t, []any{true, 0}, []any{err != nil, len(w.backend.recorded())})
		})
	}
}

// A stop answer that does not name the connection marks the row: the next
// stop sends no call, and only the operator release ends the row.
func TestDeallocate_should_mark_a_row_whose_stop_answer_did_not_name_the_connection(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.backend.stopErr = fleet.ErrConnectionNotUsed
	require.Error(t, mgr.Deallocate(t.Context(), id))
	calls := len(w.backend.recorded())

	err := mgr.Deallocate(t.Context(), id)

	assert.Equal(t, []any{true, calls}, []any{errors.Is(err, fleet.ErrRowNotStoppable), len(w.backend.recorded())})
}

// Each stop that this server cannot do has a true fixed text for the owner,
// which names the setting that is the cause and says that a platform
// operator must release the server.
func TestStopRefusalText_should_name_the_true_cause(t *testing.T) {
	cases := map[string]struct {
		arrange func(t *testing.T, w *connWorld) (*fleet.Manager, fleet.AllocationID)
		want    []string
		notWant string
	}{
		"FLEET_BACKEND changed": {
			arrange: func(t *testing.T, w *connWorld) (*fleet.Manager, fleet.AllocationID) {
				alloc, err := w.manager().Allocate(t.Context(), connReq(defaultFleetID))
				require.NoError(t, err)
				return fleet.NewManager(w.store, w.fleets, &connBackend{name: "plugin:new"}, w.opts), alloc.ID
			},
			want: []string{"FLEET_BACKEND", "platform operator"}, notWant: "FLEET_PROJECT_PLUGINS",
		},
		"FLEET_BACKEND emptied": {
			arrange: func(t *testing.T, w *connWorld) (*fleet.Manager, fleet.AllocationID) {
				alloc, err := w.manager().Allocate(t.Context(), connReq(defaultFleetID))
				require.NoError(t, err)
				return fleet.NewManager(w.store, w.fleets, nil, w.opts), alloc.ID
			},
			want: []string{"FLEET_BACKEND", "platform operator"}, notWant: "FLEET_PROJECT_PLUGINS",
		},
		"plugin left FLEET_PROJECT_PLUGINS": {
			arrange: func(t *testing.T, w *connWorld) (*fleet.Manager, fleet.AllocationID) {
				id := startOnConnection(t, w, w.manager(), nil)
				opts := w.opts
				opts.ProjectBackends = map[string]fleet.Backend{}
				return fleet.NewManager(w.store, w.fleets, w.backend, opts), id
			},
			want: []string{"FLEET_PROJECT_PLUGINS", "platform operator"}, notWant: "FLEET_BACKEND",
		},
		"start that did not use the connection": {
			arrange: func(t *testing.T, w *connWorld) (*fleet.Manager, fleet.AllocationID) {
				mgr := w.manager()
				id := startOnConnection(t, w, mgr, nil)
				w.store.setLabel(id, fleet.ConnectionNotUsedLabel, "true")
				return mgr, id
			},
			want: []string{"did not run", "platform operator"}, notWant: "FLEET_",
		},
		"connection deleted": {
			arrange: func(t *testing.T, w *connWorld) (*fleet.Manager, fleet.AllocationID) {
				mgr := w.manager()
				id := startOnConnection(t, w, mgr, nil)
				w.conns.update(7, func(c *fleet.Connection) { c.DeletedAt = ptr(time.Now()) })
				return mgr, id
			},
			want: []string{"deleted", "platform operator"}, notWant: "FLEET_",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			mgr, id := tc.arrange(t, w)

			text, ok := fleet.StopRefusalText(mgr.Deallocate(t.Context(), id))

			assert.Equal(t, []bool{true, true, true, false},
				[]bool{ok, strings.Contains(text, tc.want[0]), strings.Contains(text, tc.want[1]), strings.Contains(text, tc.notWant)}, text)
		})
	}
}

func TestStopRefusalText_should_ask_to_try_again_while_the_start_runs(t *testing.T) {
	text, ok := fleet.StopRefusalText(fmt.Errorf("%w: allocation 1", fleet.ErrStartInProgress))

	assert.Equal(t, []bool{true, true, false},
		[]bool{ok, strings.Contains(text, "try again"), strings.Contains(text, "platform operator")}, text)
}

// The host never stores or shows an answer that a hostile cluster can shape:
// a long reference, an address with a line break, a zone or a bad port, an
// unknown protocol. The start fails in the plugin class with no more try,
// the server is stopped at once (by a good reference, then by the label),
// and the row keeps no reference.
func TestAllocate_should_refuse_a_bad_answer_of_the_plugin(t *testing.T) {
	long := strings.Repeat("r", 1048576)
	cases := map[string]fleet.Allocation{
		"reference of 1 MB":      {BackendRef: long, Address: "203.0.113.9:7777"},
		"line break in address":  {BackendRef: "ns/gs-1", Address: "203.0.113.9:7777\nX-Evil: 1"},
		"line break in a zone":   {BackendRef: "ns/gs-1", Address: "[fe80::1%\r\nX: 1]:7777"},
		"zone":                   {BackendRef: "ns/gs-1", Address: "[fe80::1%eth0]:7777"},
		"negative port":          {BackendRef: "ns/gs-1", Address: "203.0.113.9:-5"},
		"port above 65535":       {BackendRef: "ns/gs-1", Address: "203.0.113.9:70000"},
		"port 0":                 {BackendRef: "ns/gs-1", Address: "203.0.113.9:0"},
		"space in a name":        {BackendRef: "ns/gs-1", Address: "game server.example.com:7777"},
		"name of 254 bytes":      {BackendRef: "ns/gs-1", Address: strings.Repeat("a", 254) + ":7777"},
		"unknown protocol":       {BackendRef: "ns/gs-1", Address: "203.0.113.9:7777", Protocol: "sctp"},
		"control in a reference": {BackendRef: "ns/gs-1\x1b[2J", Address: "203.0.113.9:7777"},
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			w.opts.Retries = 2
			w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
				a := answer
				a.Status = fleet.StatusReady
				return &a, nil
			}

			_, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

			require.Len(t, w.store.markFailedIDs, 1)
			row, getErr := w.store.Get(t.Context(), w.store.markFailedIDs[0])
			require.NoError(t, getErr)
			assert.Equal(t, []any{true, "", false, 1}, []any{errors.Is(err, fleet.ErrConnectionPlugin), row.BackendRef, w.store.markFailedMayRun, countCalls(w.backend, "allocate")}, "%v", err)
		})
	}
}

func countCalls(b *connBackend, name string) int {
	n := 0
	for _, c := range b.callNames() {
		if c == name {
			n++
		}
	}
	return n
}

// A good reference next to a bad address is stopped at once.
func TestAllocate_should_stop_the_server_of_a_good_reference_after_a_bad_answer(t *testing.T) {
	w := newConnWorld()
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "ns/gs-1", Address: "203.0.113.9:0", Status: fleet.StatusReady}, nil
	}

	_, _ = w.manager().Allocate(t.Context(), connReq(connFleetID))

	assert.Equal(t, []string{"allocate", "deallocate", "cleanup"}, w.backend.callNames())
}

// When the stop of a good reference fails, the row keeps that reference and
// stays live, so the cleanup job stops the server by it.
func TestAllocate_should_keep_the_good_reference_when_its_stop_fails_after_a_bad_answer(t *testing.T) {
	w := newConnWorld()
	w.backend.stopErr = fleet.ErrConnectionUnreachable
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "ns/gs-1", Address: "203.0.113.9:0", Status: fleet.StatusReady}, nil
	}

	_, _ = w.manager().Allocate(t.Context(), connReq(connFleetID))

	require.Len(t, w.store.markFailedIDs, 1)
	row, err := w.store.Get(t.Context(), w.store.markFailedIDs[0])
	require.NoError(t, err)
	assert.Equal(t, []any{"ns/gs-1", true}, []any{row.BackendRef, w.store.markFailedMayRun})
}

// A bad reference is never stored. When the label cleanup fails too, the row
// stays live with no reference, and the cleanup job stops by the label.
func TestAllocate_should_keep_a_live_row_when_the_label_cleanup_fails_after_a_bad_reference(t *testing.T) {
	w := newConnWorld()
	w.backend.cleanupErr = fleet.ErrConnectionUnreachable
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "ns/gs\n1", Address: "203.0.113.9:7777", Status: fleet.StatusReady}, nil
	}

	_, _ = w.manager().Allocate(t.Context(), connReq(connFleetID))

	require.Len(t, w.store.markFailedIDs, 1)
	row, err := w.store.Get(t.Context(), w.store.markFailedIDs[0])
	require.NoError(t, err)
	assert.Equal(t, []any{"", true}, []any{row.BackendRef, w.store.markFailedMayRun})
}

// A start that did not use the connection keeps its reference for an
// operator, but only a reference that the host accepts.
func TestAllocate_should_store_no_bad_reference_when_the_plugin_did_not_use_the_connection(t *testing.T) {
	w := newConnWorld()
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: strings.Repeat("r", 1048576) + "\x1b[2J"}, fleet.ErrConnectionNotUsed
	}

	_, _ = w.manager().Allocate(t.Context(), connReq(connFleetID))

	require.Len(t, w.store.markFailedIDs, 1)
	row, err := w.store.Get(t.Context(), w.store.markFailedIDs[0])
	require.NoError(t, err)
	assert.Equal(t, []any{"", true}, []any{row.BackendRef, w.store.markFailedMayRun})
}

func TestAllocate_should_accept_a_good_answer(t *testing.T) {
	cases := map[string]fleet.Allocation{
		"ip and port":     {BackendRef: "ns/gs-1", Address: "203.0.113.9:7777", Protocol: "udp"},
		"ipv6 and port":   {BackendRef: "ns/gs-1", Address: "[2001:db8::1]:7777", Protocol: "tcp"},
		"name and port":   {BackendRef: "ns/gs-1", Address: "gs-1.example.com:7777", Protocol: "tcpudp"},
		"ip with no port": {BackendRef: "ns/gs-1", Address: "203.0.113.9"},
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
				a := answer
				a.Status = fleet.StatusReady
				return &a, nil
			}

			_, err := w.manager().Allocate(t.Context(), connReq(connFleetID))

			assert.NoError(t, err)
		})
	}
}

// A listed server with a bad reference is not used: the job would compare
// or stop with it.
func TestConnectionServers_should_drop_a_server_with_a_bad_reference(t *testing.T) {
	w := newConnWorld()
	w.backend.list = []fleet.RunningServer{{BackendRef: "ns/gs-1"}, {BackendRef: strings.Repeat("r", 4096)}, {BackendRef: "ns/gs\n2"}}

	got, err := w.manager().ConnectionServers(t.Context(), 2, 7)

	require.NoError(t, err)
	assert.Equal(t, []fleet.RunningServer{{BackendRef: "ns/gs-1"}}, got)
}

// A call slot is given back after a failed call: with a limit of 1, the next
// call on the connection is not refused as busy.
func TestLimiter_should_give_the_slot_back_after_a_failed_call(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		w := newConnWorld()
		w.opts.MaxConnectionCallsInFlight = 1
		w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
			return nil, fleet.ErrConnectionUnreachable
		}
		mgr := w.manager()
		_, _ = mgr.Allocate(t.Context(), connReq(connFleetID))

		_, err := mgr.Allocate(t.Context(), connReq(connFleetID))

		assert.False(t, errors.Is(err, fleet.ErrConnectionBusy), "got %v", err)
	})
	t.Run("stop", func(t *testing.T) {
		w := newConnWorld()
		w.opts.MaxConnectionCallsInFlight = 1
		mgr := w.manager()
		id := startOnConnection(t, w, mgr, nil)
		w.backend.stopErr = fleet.ErrConnectionUnreachable
		first, cancelFirst := context.WithTimeout(t.Context(), time.Second)
		defer cancelFirst()
		_ = mgr.Deallocate(first, id)
		w.backend.stopErr = nil
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		err := mgr.Deallocate(ctx, id)

		assert.NoError(t, err)
	})
}

// While another call holds the only slot of a connection, each kind of
// plugin call on it waits for the slot and is refused as busy when its
// context ends. A slow cluster then holds only its own calls.
func TestLimiter_should_hold_each_call_kind_of_a_connection(t *testing.T) {
	cases := map[string]func(t *testing.T, w *connWorld, mgr *fleet.Manager, id fleet.AllocationID, ctx context.Context) error{
		"start": func(t *testing.T, _ *connWorld, mgr *fleet.Manager, _ fleet.AllocationID, ctx context.Context) error {
			_, err := mgr.Allocate(ctx, connReq(connFleetID))
			return err
		},
		"stop": func(t *testing.T, _ *connWorld, mgr *fleet.Manager, id fleet.AllocationID, ctx context.Context) error {
			return mgr.Deallocate(ctx, id)
		},
		"stop of a listed server": func(t *testing.T, _ *connWorld, mgr *fleet.Manager, id fleet.AllocationID, ctx context.Context) error {
			return mgr.StopRowServer(ctx, id, "ns/gs-1")
		},
		"status": func(t *testing.T, _ *connWorld, mgr *fleet.Manager, id fleet.AllocationID, ctx context.Context) error {
			_, err := mgr.ServerStatus(ctx, id)
			return err
		},
		"list": func(t *testing.T, _ *connWorld, mgr *fleet.Manager, _ fleet.AllocationID, ctx context.Context) error {
			_, err := mgr.ConnectionServers(ctx, 2, 7)
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			w.opts.MaxConnectionCallsInFlight = 1
			mgr := w.manager()
			id := startOnConnection(t, w, mgr, nil)
			release := fleet.HoldConnectionSlotForTest(t, mgr, 7)
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()

			err := call(t, w, mgr, id, ctx)

			assert.ErrorIs(t, err, fleet.ErrConnectionBusy)
		})
	}
}

// A row with no reference is stopped by its label: that call takes a slot
// too.
func TestLimiter_should_hold_the_stop_by_label(t *testing.T) {
	w := newConnWorld()
	w.opts.MaxConnectionCallsInFlight = 1
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		return &fleet.Allocation{Address: "203.0.113.9:7777", Status: fleet.StatusReady}, nil
	}
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, map[string]string{fleet.ResolutionLabel: "mm_label"})
	release := fleet.HoldConnectionSlotForTest(t, mgr, 7)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	err := mgr.Deallocate(ctx, id)

	assert.ErrorIs(t, err, fleet.ErrConnectionBusy)
}

// The cleanup of a failed try runs inside the slot of the start: it does
// not take a second one, so with a limit of 1 it is not refused as busy.
func TestLimiter_should_run_the_cleanup_of_a_try_in_the_slot_of_the_start(t *testing.T) {
	w := newConnWorld()
	w.opts.MaxConnectionCallsInFlight = 1
	w.opts.Retries = 1
	tries := 0
	w.backend.allocate = func(context.Context, *fleet.Connection) (*fleet.Allocation, error) {
		tries++
		if tries == 1 {
			return nil, fleet.ErrConnectionUnreachable
		}
		return &fleet.Allocation{BackendRef: "ns/gs-2", Address: "203.0.113.9:7777", Status: fleet.StatusReady}, nil
	}
	mgr := w.manager()

	_, err := mgr.Allocate(t.Context(), connReq(connFleetID))

	require.NoError(t, err)
	assert.Contains(t, w.backend.callNames(), "cleanup")
}

// A watch is open for long. It takes a slot of its own kind, so an open
// watch never holds a stop, and the watches of one connection are limited.
func TestLimiter_should_limit_the_watches_of_a_connection_apart_from_the_calls(t *testing.T) {
	w := newConnWorld()
	w.opts.MaxConnectionCallsInFlight = 1
	w.backend.watchOpen = true
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	first, err := mgr.Watch(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, first)
	stopCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	_, second := mgr.Watch(t.Context(), id)
	status, statusErr := mgr.ServerStatus(stopCtx, id)

	assert.Equal(t, []any{true, fleet.StatusReady, nil}, []any{errors.Is(second, fleet.ErrConnectionBusy), status, statusErr})
}

// A watch update keeps its status, but an address that the host does not
// accept is not passed on.
func TestWatch_should_drop_an_address_that_the_host_does_not_accept(t *testing.T) {
	w := newConnWorld()
	w.backend.updates = []fleet.StatusUpdate{
		{Status: fleet.StatusReady, Address: "203.0.113.9:7777"},
		{Status: fleet.StatusReady, Address: "203.0.113.9:7777\r\nX: 1"},
		{Status: fleet.StatusReady, Address: "[fe80::1%\r\nX: 1]:7777"},
	}
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)

	ch, err := mgr.Watch(t.Context(), id)
	require.NoError(t, err)
	var got []fleet.StatusUpdate
	for u := range ch {
		got = append(got, u)
	}

	assert.Equal(t, []fleet.StatusUpdate{{Status: fleet.StatusReady, Address: "203.0.113.9:7777"}, {Status: fleet.StatusReady}, {Status: fleet.StatusReady}}, got)
}

// The slot of a watch is given back when the stream ends.
func TestLimiter_should_give_the_watch_slot_back_when_the_stream_ends(t *testing.T) {
	w := newConnWorld()
	w.opts.MaxConnectionCallsInFlight = 1
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	first, err := mgr.Watch(t.Context(), id)
	require.NoError(t, err)
	for range first {
	}

	_, err = mgr.Watch(t.Context(), id)

	assert.NoError(t, err)
}

// The test, the health probe and the forget call of a connection take a
// slot of the same limit as the calls of the manager.
func TestLimiter_should_hold_the_test_and_the_forget_of_a_connection(t *testing.T) {
	cases := map[string]func(a *fleet.ConnectionAdmin, cb *slotConnBackend, c *fleet.Connection) error{
		"test": func(a *fleet.ConnectionAdmin, cb *slotConnBackend, c *fleet.Connection) error {
			_, err := fleet.RunTestForTest(t.Context(), a, cb, c)
			return err
		},
		"forget": func(a *fleet.ConnectionAdmin, cb *slotConnBackend, c *fleet.Connection) error {
			fleet.ForgetForTest(t.Context(), a, cb, c.ID)
			if cb.forgets > 0 {
				return nil
			}
			return fleet.ErrConnectionBusy
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld()
			w.opts.MaxConnectionCallsInFlight = 1
			admin := fleet.NewConnectionAdmin(nil, fleet.ConnectionAdminOptions{})
			w.opts.ConnectionAdmin = admin
			mgr := w.manager()
			release := fleet.HoldConnectionSlotForTest(t, mgr, 7)
			defer release()
			cb := &slotConnBackend{}

			err := call(admin, cb, &fleet.Connection{ID: 7, ProjectID: 2})

			assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionBusy), cb.tests})
		})
	}
}

// The test of values that are not saved yet has no connection id: it takes
// a slot of its project, so the tests of one project are limited too.
func TestLimiter_should_hold_the_test_of_an_unsaved_connection_by_project(t *testing.T) {
	w := newConnWorld()
	w.opts.MaxConnectionCallsInFlight = 1
	admin := fleet.NewConnectionAdmin(nil, fleet.ConnectionAdminOptions{})
	w.opts.ConnectionAdmin = admin
	w.manager()
	cb := &slotConnBackend{block: make(chan struct{}), started: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = fleet.RunTestForTest(t.Context(), admin, cb, &fleet.Connection{ProjectID: 2})
	}()
	<-cb.started
	other := &slotConnBackend{}

	_, busy := fleet.RunTestForTest(t.Context(), admin, other, &fleet.Connection{ProjectID: 2})
	_, otherProject := fleet.RunTestForTest(t.Context(), admin, other, &fleet.Connection{ProjectID: 3})
	close(cb.block)
	<-done

	assert.Equal(t, []bool{true, false}, []bool{errors.Is(busy, fleet.ErrConnectionBusy), errors.Is(otherProject, fleet.ErrConnectionBusy)})
}

// slotConnBackend is the test and forget side of a plugin.
type slotConnBackend struct {
	mu      sync.Mutex
	tests   int
	forgets int
	block   chan struct{}
	started chan struct{}
}

func (b *slotConnBackend) ConnectionFields() ([]fleet.ConnectionField, error) { return nil, nil }

func (b *slotConnBackend) TestConnection(ctx context.Context, _ *fleet.Connection) (fleet.TestResult, error) {
	b.mu.Lock()
	b.tests++
	b.mu.Unlock()
	if b.block != nil {
		close(b.started)
		<-b.block
	}
	return fleet.TestResult{Reachable: true, CredentialsOK: true}, nil
}

func (b *slotConnBackend) ForgetConnection(context.Context, int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.forgets++
	return nil
}

// The limiter keeps an entry only while a call uses the connection, so the
// map does not keep one for each connection id for all time.
func TestLimiter_should_drop_the_entry_of_a_connection_with_no_call(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	require.NoError(t, mgr.Deallocate(t.Context(), id))

	assert.Equal(t, 0, fleet.LimiterEntriesForTest(mgr))
}

func TestCheckRecheckedConnection(t *testing.T) {
	req := fleet.AllocationRequest{TenantID: 1, ProjectID: 2}
	ref := fleet.ConnectionRef{ID: 7, LockedVersion: 3}
	cases := map[string]struct {
		c    fleet.Connection
		want error
	}{
		"same":            {c: fleet.Connection{ID: 7, TenantID: 1, ProjectID: 2, LockedVersion: 3}},
		"another tenant":  {c: fleet.Connection{ID: 7, TenantID: 9, ProjectID: 2, LockedVersion: 3}, want: fleet.ErrConnectionGone},
		"another project": {c: fleet.Connection{ID: 7, TenantID: 1, ProjectID: 9, LockedVersion: 3}, want: fleet.ErrConnectionGone},
		"a locked change": {c: fleet.Connection{ID: 7, TenantID: 1, ProjectID: 2, LockedVersion: 4}, want: fleet.ErrConnectionChanged},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := fleet.CheckRecheckedForTest(&tc.c, req, ref)

			if tc.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestConnectionServers_should_refuse_a_deleted_connection(t *testing.T) {
	w := newConnWorld()
	w.conns.update(8, func(c *fleet.Connection) { c.DeletedAt = ptr(time.Now()) })

	_, err := w.manager().ConnectionServers(t.Context(), 2, 8)

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionNotFound), len(w.backend.recorded())})
}
