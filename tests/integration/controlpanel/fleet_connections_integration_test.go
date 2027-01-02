//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/netguard"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// connLog keeps each log line of the package, so a test can check that a
// secret is in none. The tests run in parallel; each test looks for its own
// marker only.
var connLog = &lockedBuffer{}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func init() {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, connLog), &slog.HandlerOptions{Level: slog.LevelDebug})))
}

// demoFields is the field list of the test plugin.
var demoFields = []fleet.ConnectionField{
	{Key: "api_url", Label: "API URL", Type: fleet.FieldURL, Required: true, LockedWhileActive: true},
	{Key: "namespace", Label: "Namespace", Type: fleet.FieldText, Required: true, LockedWhileActive: true},
	{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true},
	{Key: "extra_token", Label: "Extra token", Type: fleet.FieldSecret},
}

// connPlugin is a project plugin that serves connections. It counts its
// test and forget calls and keeps the token of the last test.
type connPlugin struct {
	mu        sync.Mutex
	result    fleet.TestResult
	tests     int
	forgets   int
	lastToken string
	lastExtra string
}

func newConnPlugin() *connPlugin {
	return &connPlugin{result: fleet.TestResult{Reachable: true, CredentialsOK: true}}
}

func (*connPlugin) Name() string { return "plugin:demo" }

func (*connPlugin) Allocate(context.Context, *fleet.Connection, fleet.AllocationRequest) (*fleet.Allocation, error) {
	return nil, fleet.ErrUnsupported
}

func (*connPlugin) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	return nil
}

func (*connPlugin) Status(context.Context, *fleet.Connection, fleet.AllocationID, string) (fleet.Status, error) {
	return fleet.StatusReady, nil
}

func (*connPlugin) Watch(context.Context, *fleet.Connection, fleet.AllocationID, string) (<-chan fleet.StatusUpdate, error) {
	return nil, fleet.ErrUnsupported
}

func (*connPlugin) HealthCheck(context.Context, *fleet.Connection) error { return nil }

func (*connPlugin) ConnectionFields() ([]fleet.ConnectionField, error) { return demoFields, nil }

func (*connPlugin) Fields() []fleet.ConnectionField { return demoFields }

func (p *connPlugin) TestConnection(_ context.Context, c *fleet.Connection) (fleet.TestResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tests++
	p.lastToken, p.lastExtra = c.Secrets["token"], c.Secrets["extra_token"]
	return p.result, nil
}

func (p *connPlugin) ForgetConnection(context.Context, int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.forgets++
	return nil
}

func (p *connPlugin) setResult(r fleet.TestResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.result = r
}

// calls returns the number of test and forget calls.
func (p *connPlugin) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tests + p.forgets
}

func (p *connPlugin) secrets() (token, extra string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastToken, p.lastExtra
}

var unreachable = fleet.TestResult{Reachable: false}

type connPanelOptions struct {
	fleetEnabled   bool
	plugins        []string
	grantsA        []string
	maxPerProject  int
	testsPerMinute int
}

func defaultConnOptions() connPanelOptions {
	return connPanelOptions{
		fleetEnabled: true, plugins: []string{"demo"},
		grantsA:       []string{"dedicated_servers", "fleet_plugin_backend", "fleet_connections"},
		maxPerProject: 5, testsPerMinute: 20,
	}
}

// connPanel is the control panel with a connection admin on the test
// plugin. Tenant A has projects a1 and a2, tenant B has b1. Tenant B has
// both grants.
type connPanel struct {
	srv     *httptest.Server
	raw     *pgxpool.Pool
	authz   *rbac.Authorizer
	plugin  *connPlugin
	tenantA int64
	a1, a2  int64
	tenantB int64
	b1      int64
}

func newConnPanel(t *testing.T, o connPanelOptions) connPanel {
	t.Helper()
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()
	p := connPanel{raw: raw, plugin: newConnPlugin()}
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('tenant-a') RETURNING id`).Scan(&p.tenantA))
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('tenant-b') RETURNING id`).Scan(&p.tenantB))
	p.a1 = createLeaderboardProject(t, raw, p.tenantA, "a1")
	p.a2 = createLeaderboardProject(t, raw, p.tenantA, "a2")
	p.b1 = createLeaderboardProject(t, raw, p.tenantB, "b1")
	grant := func(tenantID int64, features ...string) {
		for _, f := range features {
			_, err := raw.Exec(ctx, `INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES ($1, $2, true)`, tenantID, f)
			require.NoError(t, err)
		}
	}
	grant(p.tenantA, o.grantsA...)
	grant(p.tenantB, "dedicated_servers", "fleet_connections")

	var err error
	p.authz, err = rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(p.authz.Close)
	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	cipher, err := secretseal.NewDataCipher(key)
	require.NoError(t, err)
	conns, err := fleet.NewConnectionStore(pool, cipher)
	require.NoError(t, err)
	plugins := map[string]fleet.Backend{"plugin:demo": p.plugin}
	admin := fleet.NewConnectionAdmin(conns, fleet.ConnectionAdminOptions{
		Plugins: plugins, Grants: p.authz, MaxPerProject: o.maxPerProject, TestsPerMinute: o.testsPerMinute,
		TestTimeout: 5 * time.Second, Policy: netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
	})
	fleets := fleet.NewPostgresFleetStore(pool, cipher)
	fleets.Grants = p.authz
	store := fleet.NewPostgresStore(pool)
	store.Grants = p.authz
	mgr := fleet.NewManager(store, fleets, panelPlugin{}, fleet.ManagerOptions{
		Grants: p.authz, ProjectBackends: plugins, Connections: conns, ConnectionAdmin: admin,
	})
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Mailer: noopMailer, RBAC: p.authz, Fleet: mgr,
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
		Config: controlpanel.Config{Mount: true, FleetEnabled: o.fleetEnabled, FleetProjectPlugins: o.plugins},
	}))
	p.srv = httptest.NewServer(root)
	t.Cleanup(p.srv.Close)
	return p
}

// user signs in a new member of the tenant with the membership role, and
// with the fleet operator role when operator is set.
func (p connPanel) user(t *testing.T, email string, tenantID int64, role string, operator bool) (*http.Client, string) {
	t.Helper()
	id := createVerifiedUser(t, p.raw, email)
	addMembership(t, p.raw, p.authz, id, tenantID, role)
	if operator {
		require.NoError(t, p.authz.AddControlPanelRole(id, tenantID, rbac.RoleFleetOperator))
	}
	return loginAsAdmin(t, p.srv, p.raw, id, email)
}

func (p connPanel) owner(t *testing.T) (*http.Client, string) {
	t.Helper()
	return p.user(t, "owner-a@example.com", p.tenantA, "owner", false)
}

func idString(id int64) string { return strconv.FormatInt(id, 10) }

// url is the path of a connection route of the project, rest included.
func (p connPanel) url(tenantID, projectID int64, rest string) string {
	return p.srv.URL + pathControlPanel + "/tenants/" + idString(tenantID) + "/projects/" + idString(projectID) + "/fleets/connections" + rest
}

func createForm(csrf, name, token string) url.Values {
	return url.Values{
		"_csrf": {csrf}, "plugin": {"demo"}, "name": {name},
		"setting_api_url": {"https://203.0.113.10"}, "setting_namespace": {"games"}, "secret_token": {token},
	}
}

// create saves a connection of a1 through the page and returns its id.
func (p connPanel) create(t *testing.T, c *http.Client, csrf, name, token string) int64 {
	t.Helper()
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, ""), createForm(csrf, name, token))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	var id int64
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT id FROM fleet_connections WHERE project_id = $1 AND name = $2 AND deleted_at IS NULL`, p.a1, name).Scan(&id))
	return id
}

// connState is the stored state of a connection that a refused write must
// not change.
func (p connPanel) connState(t *testing.T, id int64) string {
	t.Helper()
	var s string
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT name || ' ' || version || ' ' || (deleted_at IS NULL) || ' ' || credentials::text FROM fleet_connections WHERE id = $1`, id).Scan(&s))
	return s
}

func (p connPanel) liveConnections(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM fleet_connections WHERE deleted_at IS NULL`).Scan(&n))
	return n
}

// changeForm is the change form of connection id with version.
func changeForm(csrf string, version int64, name string) url.Values {
	return url.Values{
		"_csrf": {csrf}, "version": {idString(version)}, "name": {name},
		"setting_api_url": {"https://203.0.113.10"}, "setting_namespace": {"games"},
	}
}

// routeCall is one connection route with the form it sends.
type routeCall struct {
	name   string
	method string
	rest   string
	form   func(csrf string) url.Values
}

// connectionRoutes are the routes of connection id.
func connectionRoutes(id int64) []routeCall {
	return []routeCall{
		{"list", http.MethodGet, "", nil},
		{"new", http.MethodGet, "/new", nil},
		{"fields", http.MethodGet, "/new/form?plugin=demo", nil},
		{"detail", http.MethodGet, "/" + idString(id), nil},
		{"create", http.MethodPost, "", func(csrf string) url.Values { return createForm(csrf, "other", "tok-OTHER") }},
		{"change", http.MethodPost, "/" + idString(id), func(csrf string) url.Values { return changeForm(csrf, 1, "renamed") }},
		{"test", http.MethodPost, "/" + idString(id) + "/test", func(csrf string) url.Values { return url.Values{"_csrf": {csrf}} }},
		{"delete", http.MethodPost, "/" + idString(id) + "/delete", func(csrf string) url.Values { return url.Values{"_csrf": {csrf}} }},
		{"test values", http.MethodPost, "/test", func(csrf string) url.Values { return createForm(csrf, "other", "tok-OTHER") }},
		{"test changed values", http.MethodPost, "/" + idString(id) + "/test-values", func(csrf string) url.Values {
			f := changeForm(csrf, 1, "renamed")
			f.Set("secret_token", "tok-OTHER")
			return f
		}},
	}
}

func (p connPanel) call(t *testing.T, c *http.Client, csrf, base string, rc routeCall) (*http.Response, string) {
	t.Helper()
	if rc.method == http.MethodGet {
		return tfGet(t, c, base+rc.rest)
	}
	return tfPostForm(t, c, base+rc.rest, rc.form(csrf))
}

func TestCreateConnectionHandler_should_not_save_when_the_test_fails(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	p.plugin.setResult(unreachable)

	// Act
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, ""), createForm(csrf, "eu", "tok-NOTSAVED"))

	// Assert
	assert.Equal(t,
		[]any{http.StatusUnprocessableEntity, 0, true},
		[]any{resp.StatusCode, p.liveConnections(t), strings.Contains(body, fleet.ErrConnectionUnreachable.Error())})
}

func TestConnectionPage_should_never_render_a_stored_secret(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	const marker = "tok-MARKER-5a1f9c"
	const replaced = "tok-REPLACED-6b2e0d"
	const unsaved = "tok-UNSAVED-7c3f1e"
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, ""), createForm(csrf, "eu", marker))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	id := p.create(t, c, csrf, "us", marker)
	var seen []string
	keep := func(resp *http.Response, body string) {
		seen = append(seen, body, resp.Header.Get("Location"))
		if loc := resp.Header.Get("Location"); loc != "" {
			_, page := tfGet(t, c, p.srv.URL+loc)
			seen = append(seen, page)
		}
	}
	keep(resp, body)

	// Act: each page, a form error, a failed test of new values, and a
	// failed test of the saved values.
	keep(tfGet(t, c, p.url(p.tenantA, p.a1, "")))
	keep(tfGet(t, c, p.url(p.tenantA, p.a1, "/"+idString(id))))
	keep(tfGet(t, c, p.url(p.tenantA, p.a1, "/new/form?plugin=demo")))
	badName := changeForm(csrf, 1, "")
	keep(tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)), badName))
	p.plugin.setResult(unreachable)
	replace := changeForm(csrf, 1, "us")
	replace.Set("secret_token", replaced)
	keep(tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)), replace))
	keep(tfPostForm(t, c, p.url(p.tenantA, p.a1, ""), createForm(csrf, "ap", unsaved)))
	keep(tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test"), url.Values{"_csrf": {csrf}}))
	keep(tfGet(t, c, p.url(p.tenantA, p.a1, "/"+idString(id))))
	seen = append(seen, connLog.String())

	// Assert
	all := strings.Join(seen, "\n")
	assert.Equal(t,
		[]bool{false, false, false, true},
		[]bool{strings.Contains(all, marker), strings.Contains(all, replaced), strings.Contains(all, unsaved), strings.Contains(all, fleet.ErrConnectionUnreachable.Error())})
}

func TestConnectionPage_should_render_each_secret_input_empty(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-STORED-1")

	// Act
	_, body := tfGet(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)))

	// Assert
	assert.Equal(t,
		[]bool{true, true, false},
		[]bool{
			strings.Contains(body, `type="password" name="secret_token" autocomplete="new-password"`),
			strings.Contains(body, `>set</span>`),
			strings.Contains(body, `name="secret_token" value=`),
		})
}

func TestUpdateConnectionHandler_should_keep_the_secret_when_its_input_is_empty(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-KEPT-1")

	// Act
	resp, _ := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)), changeForm(csrf, 1, "eu-renamed"))

	// Assert
	token, _ := p.plugin.secrets()
	assert.Equal(t, []any{http.StatusSeeOther, "tok-KEPT-1"}, []any{resp.StatusCode, token})
}

func TestUpdateConnectionHandler_should_remove_an_optional_secret_that_is_checked(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-MAIN-1")
	add := changeForm(csrf, 1, "eu")
	add.Set("secret_extra_token", "tok-EXTRA-1")
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)), add)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	remove := changeForm(csrf, 2, "eu")
	remove.Set("clear_secret", "extra_token")

	// Act
	resp, _ = tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)), remove)

	// Assert
	token, extra := p.plugin.secrets()
	assert.Equal(t, []any{http.StatusSeeOther, "tok-MAIN-1", ""}, []any{resp.StatusCode, token, extra})
}

func TestUpdateConnectionHandler_should_refuse_a_stale_version(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")
	first, _ := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)), changeForm(csrf, 1, "first"))
	require.Equal(t, http.StatusSeeOther, first.StatusCode)

	// Act
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)), changeForm(csrf, 1, "second"))

	// Assert
	assert.Equal(t,
		[]any{http.StatusConflict, true, "first"},
		[]any{resp.StatusCode, strings.Contains(body, writeText(fleet.ErrConnectionStale)), p.connName(t, id)})
}

func (p connPanel) connName(t *testing.T, id int64) string {
	t.Helper()
	var name string
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT name FROM fleet_connections WHERE id = $1`, id).Scan(&name))
	return name
}

func TestCreateConnectionHandler_should_refuse_a_connection_over_the_limit(t *testing.T) {
	// Arrange
	o := defaultConnOptions()
	o.maxPerProject = 1
	p := newConnPanel(t, o)
	c, csrf := p.owner(t)
	p.create(t, c, csrf, "eu", "tok-1")

	// Act
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, ""), createForm(csrf, "us", "tok-2"))

	// Assert
	assert.Equal(t,
		[]any{http.StatusConflict, true, 1},
		[]any{resp.StatusCode, strings.Contains(body, writeText(fleet.ErrConnectionLimit)), p.liveConnections(t)})
}

func TestDeleteConnectionHandler_should_refuse_while_a_server_can_run(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")
	ctx := context.Background()
	var fleetID int64
	require.NoError(t, p.raw.QueryRow(ctx,
		`INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id, deleted_at)
		 VALUES ($1, $2, 'gone', 'plugin:demo', $3, now()) RETURNING id`, p.tenantA, p.a1, id).Scan(&fleetID))
	_, err := p.raw.Exec(ctx,
		`INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, connection_id)
		 VALUES ($1, $2, $3, 'plugin:demo', 'ref-1', 'ready', $4)`, p.tenantA, p.a1, fleetID, id)
	require.NoError(t, err)

	// Act
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/delete"), url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t,
		[]any{http.StatusConflict, true, 1},
		[]any{resp.StatusCode, strings.Contains(body, writeText(fleet.ErrConnectionInUse)), p.liveConnections(t)})
}

func TestDeleteConnectionHandler_should_delete_a_connection_that_nothing_uses(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")

	// Act
	resp, _ := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/delete"), url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t, []int{http.StatusSeeOther, 0}, []int{resp.StatusCode, p.liveConnections(t)})
}

func TestTestConnectionHandler_should_refuse_over_the_test_limit(t *testing.T) {
	// Arrange
	o := defaultConnOptions()
	o.testsPerMinute = 1
	p := newConnPanel(t, o)
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")

	// Act
	resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test"), url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t,
		[]any{http.StatusTooManyRequests, true},
		[]any{resp.StatusCode, strings.Contains(body, writeText(fleet.ErrConnectionTestLimit))})
}

// A project of another tenant answers 404 on each route, as a missing one,
// and changes nothing, calls no plugin and uses no test budget.
func TestFleetConnectionRoutes_should_answer_404_for_a_project_of_another_tenant(t *testing.T) {
	o := defaultConnOptions()
	o.testsPerMinute = 2
	p := newConnPanel(t, o)
	ownerA, csrfA := p.owner(t)
	id := p.create(t, ownerA, csrfA, "eu", "tok-A")
	before, calls := p.connState(t, id), p.plugin.calls()
	ownerB, csrfB := p.user(t, "owner-b@example.com", p.tenantB, "owner", false)

	for _, rc := range connectionRoutes(id) {
		t.Run(rc.name, func(t *testing.T) {
			// Act: the URL names tenant B, of which the user is the owner,
			// and the project a1 of tenant A.
			resp, _ := p.call(t, ownerB, csrfB, p.url(p.tenantB, p.a1, ""), rc)

			// Assert
			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		})
	}
	test, _ := tfPostForm(t, ownerA, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test"), url.Values{"_csrf": {csrfA}})
	assert.Equal(t,
		[]any{before, calls + 1, http.StatusSeeOther, 1},
		[]any{p.connState(t, id), p.plugin.calls(), test.StatusCode, p.liveConnections(t)},
		"no row changed, no plugin call, and the test budget of a1 is left for the owner")
}

// The URL of tenant A names project a1 of tenant A: the owner of tenant B is
// not a member of tenant A.
func TestFleetConnectionRoutes_should_refuse_the_tenant_of_another_owner(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	ownerA, csrfA := p.owner(t)
	id := p.create(t, ownerA, csrfA, "eu", "tok-A")
	before, calls := p.connState(t, id), p.plugin.calls()
	ownerB, csrfB := p.user(t, "owner-b@example.com", p.tenantB, "owner", false)

	for _, rc := range connectionRoutes(id) {
		t.Run(rc.name, func(t *testing.T) {
			resp, _ := p.call(t, ownerB, csrfB, p.url(p.tenantA, p.a1, ""), rc)

			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		})
	}
	assert.Equal(t, []any{before, calls, 1}, []any{p.connState(t, id), p.plugin.calls(), p.liveConnections(t)})
}

// A connection of project a1 named in the URL of project a2 of the same
// tenant answers 404, as a missing one.
func TestFleetConnectionRoutes_should_answer_404_for_a_connection_of_another_project(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-A1")
	before, calls := p.connState(t, id), p.plugin.calls()
	var routes []routeCall
	for _, rc := range connectionRoutes(id) {
		if strings.HasPrefix(rc.rest, "/"+idString(id)) {
			routes = append(routes, rc)
		}
	}

	for _, rc := range routes {
		t.Run(rc.name, func(t *testing.T) {
			resp, _ := p.call(t, c, csrf, p.url(p.tenantA, p.a2, ""), rc)

			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		})
	}
	assert.Equal(t, []any{before, calls}, []any{p.connState(t, id), p.plugin.calls()}, "no row changed and no plugin call")
}

// roleCase is a member role and the status of each route for it.
type roleCase struct {
	name     string
	role     string
	operator bool
	read     int
	write    int
}

func TestFleetConnectionRoutes_should_refuse_each_role_without_the_right(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	owner, ownerCSRF := p.owner(t)
	id := p.create(t, owner, ownerCSRF, "eu", "tok-A")
	before, calls := p.connState(t, id), p.plugin.calls()
	cases := []roleCase{
		{"fleet operator", "admin", true, http.StatusOK, http.StatusForbidden},
		{"tenant admin", "admin", false, http.StatusForbidden, http.StatusForbidden},
		{"member", "member", false, http.StatusForbidden, http.StatusForbidden},
	}
	for _, rcase := range cases {
		c, csrf := p.user(t, strings.ReplaceAll(rcase.name, " ", "-")+"@example.com", p.tenantA, rcase.role, rcase.operator)
		for _, rc := range connectionRoutes(id) {
			t.Run(rcase.name+" "+rc.name, func(t *testing.T) {
				want := rcase.write
				if rc.method == http.MethodGet {
					want = rcase.read
				}

				resp, _ := p.call(t, c, csrf, p.url(p.tenantA, p.a1, ""), rc)

				assert.Equal(t, want, resp.StatusCode)
			})
		}
	}
	assert.Equal(t, []any{before, calls, 1}, []any{p.connState(t, id), p.plugin.calls(), p.liveConnections(t)})
}

func TestFleetConnectionRoutes_should_refuse_a_write_with_no_csrf_token(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-A")
	before := p.connState(t, id)

	for _, rc := range connectionRoutes(id) {
		if rc.method != http.MethodPost {
			continue
		}
		t.Run(rc.name, func(t *testing.T) {
			form := rc.form(csrf)
			form.Del("_csrf")

			resp, _ := tfPostForm(t, c, p.url(p.tenantA, p.a1, rc.rest), form)

			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		})
	}
	assert.Equal(t, []any{before, 1}, []any{p.connState(t, id), p.liveConnections(t)})
}

func TestFleetConnectionRoutes_should_answer_404_when_the_switch_is_off(t *testing.T) {
	cases := []struct {
		name         string
		fleetEnabled bool
		plugins      []string
	}{
		{"fleet switch off", false, []string{"demo"}},
		{"no project plugin", true, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := defaultConnOptions()
			o.fleetEnabled, o.plugins = tc.fleetEnabled, tc.plugins
			p := newConnPanel(t, o)
			c, csrf := p.owner(t)
			for _, rc := range connectionRoutes(1) {
				resp, _ := p.call(t, c, csrf, p.url(p.tenantA, p.a1, ""), rc)

				assert.Equal(t, http.StatusNotFound, resp.StatusCode, rc.name)
			}
		})
	}
}

func TestFleetsPage_should_show_no_connections_link_when_the_switch_is_off(t *testing.T) {
	o := defaultConnOptions()
	o.plugins = nil
	p := newConnPanel(t, o)
	c, _ := p.owner(t)

	_, body := tfGet(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/fleets")

	assert.NotContains(t, body, "/fleets/connections")
}

func TestFleetsPage_should_link_the_connections_when_the_switch_is_on(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	c, _ := p.owner(t)

	_, body := tfGet(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/fleets")

	assert.Contains(t, body, "/fleets/connections")
}

func TestFleetConnectionRoutes_should_lock_the_pages_and_refuse_writes_without_the_grant(t *testing.T) {
	o := defaultConnOptions()
	o.grantsA = []string{"dedicated_servers"}
	p := newConnPanel(t, o)
	c, csrf := p.owner(t)

	for _, rc := range connectionRoutes(1) {
		t.Run(rc.name, func(t *testing.T) {
			resp, body := p.call(t, c, csrf, p.url(p.tenantA, p.a1, ""), rc)

			if rc.method == http.MethodPost {
				assert.Equal(t, []any{http.StatusForbidden, true},
					[]any{resp.StatusCode, strings.Contains(body, "Fleet connections are not enabled for this Account Tenant.")}, body)
				return
			}
			if rc.name == "fields" {
				assert.Equal(t, http.StatusForbidden, resp.StatusCode)
				return
			}
			assert.Equal(t, []any{http.StatusOK, true}, []any{resp.StatusCode, strings.Contains(body, "Backend connections are locked")})
		})
	}
	assert.Equal(t, []int{0, 0}, []int{p.plugin.calls(), p.liveConnections(t)})
}

// The store reads no grant for a delete: the page check is the only one.
func TestFleetConnectionRoutes_should_refuse_each_write_after_the_grant_is_removed(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-A")
	_, err := p.raw.Exec(context.Background(), `DELETE FROM feature_grants WHERE tenant_id = $1 AND feature = 'fleet_connections'`, p.tenantA)
	require.NoError(t, err)
	p.authz.InvalidateFeatureGrants(p.tenantA)
	before, calls := p.connState(t, id), p.plugin.calls()

	for _, rc := range connectionRoutes(id) {
		if rc.method != http.MethodPost {
			continue
		}
		t.Run(rc.name, func(t *testing.T) {
			resp, _ := p.call(t, c, csrf, p.url(p.tenantA, p.a1, ""), rc)

			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		})
	}
	assert.Equal(t, []any{before, calls, 1}, []any{p.connState(t, id), p.plugin.calls(), p.liveConnections(t)})
}

// A role that may read the fleets but not the connections sees neither the
// connection names nor the link.
func TestFleetPage_should_hide_the_connections_from_a_role_without_their_read(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	owner, csrf := p.owner(t)
	id := p.create(t, owner, csrf, "eu-cluster", "tok-1")
	p.fleetOn(t, "arena", &id)
	_, err := p.raw.Exec(context.Background(),
		`DELETE FROM casbin_rule WHERE ptype = 'p' AND v0 = 'role:fleet_operator' AND v2 = 'project:*:fleet_connection'`)
	require.NoError(t, err)
	require.NoError(t, p.authz.ReloadPolicy())
	operator, _ := p.user(t, "operator@example.com", p.tenantA, "admin", true)
	tenant := p.srv.URL + pathControlPanel + "/tenants/" + idString(p.tenantA)
	project := tenant + "/projects/" + idString(p.a1)
	pages := map[string]string{
		"fleets":        project + "/fleets",
		"allocations":   project + "/allocations",
		"allocate form": project + "/allocations/new",
		"backends":      tenant + "/fleet/backends",
	}

	for name, page := range pages {
		t.Run(name, func(t *testing.T) {
			// Act
			resp, body := tfGet(t, operator, page)

			// Assert
			assert.Equal(t,
				[]any{http.StatusOK, false, false},
				[]any{resp.StatusCode, strings.Contains(body, "eu-cluster"), strings.Contains(body, "/fleets/connections")})
		})
	}
}

// A role with no read of the connections may still start a fleet on a
// connection, so its pages do not mark that fleet as not active.
func TestFleetPages_should_not_refuse_a_connection_fleet_to_a_role_without_the_connection_read(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	owner, csrf := p.owner(t)
	id := p.create(t, owner, csrf, "eu-cluster", "tok-1")
	p.fleetOn(t, "arena", &id)
	_, err := p.raw.Exec(context.Background(),
		`DELETE FROM casbin_rule WHERE ptype = 'p' AND v0 = 'role:fleet_operator' AND v2 = 'project:*:fleet_connection'`)
	require.NoError(t, err)
	require.NoError(t, p.authz.ReloadPolicy())
	operator, _ := p.user(t, "operator@example.com", p.tenantA, "admin", true)
	project := p.srv.URL + pathControlPanel + "/tenants/" + idString(p.tenantA) + "/projects/" + idString(p.a1)

	// Act
	_, list := tfGet(t, operator, project+"/fleets")
	_, form := tfGet(t, operator, project+"/allocations/new")

	// Assert
	assert.Equal(t,
		[]bool{false, true},
		[]bool{strings.Contains(list, "(not active)"), strings.Contains(form, `<option value="arena">arena (plugin:demo)</option>`)})
}

func TestConnectionsLockedSection_should_send_a_change_request_for_the_grant(t *testing.T) {
	// Arrange
	o := defaultConnOptions()
	o.grantsA = []string{"dedicated_servers"}
	p := newConnPanel(t, o)
	c, csrf := p.owner(t)
	_, page := tfGet(t, c, p.url(p.tenantA, p.a1, ""))
	require.Contains(t, page, `name="feature" value="fleet_connections"`)

	// Act: the fields of the request button.
	resp, _ := tfPostForm(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/settings/change-requests",
		url.Values{"_csrf": {csrf}, "kind": {"feature"}, "feature": {"fleet_connections"}})

	// Assert
	var n int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM tenant_change_requests WHERE tenant_id = $1 AND kind = 'feature' AND feature = 'fleet_connections' AND status = 'pending'`,
		p.tenantA).Scan(&n))
	assert.Equal(t, []int{http.StatusSeeOther, 1}, []int{resp.StatusCode, n})
}

// setHealth stores a health of the connection, as a probe does.
func (p connPanel) setHealth(t *testing.T, id int64, class string) {
	t.Helper()
	_, err := p.raw.Exec(context.Background(),
		`UPDATE fleet_connections SET health_class = $2, health_checked_at = now() WHERE id = $1`, id, class)
	require.NoError(t, err)
}

// fleetOn stores a live fleet of a1 on the connection, nil for the
// platform default.
func (p connPanel) fleetOn(t *testing.T, name string, connID *int64) int64 {
	t.Helper()
	var id int64
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, config, connection_id)
		 VALUES ($1, $2, $3, 'plugin:demo', '{}', $4) RETURNING id`, p.tenantA, p.a1, name, connID).Scan(&id))
	return id
}

func TestFleetPage_should_show_the_backend_and_its_health(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu-cluster", "tok-1")
	p.setHealth(t, id, "unreachable")
	p.fleetOn(t, "on-connection", &id)
	p.fleetOn(t, "on-default", nil)

	// Act
	_, body := tfGet(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/fleets")

	// Assert
	assert.Equal(t,
		[]bool{true, true, true},
		[]bool{strings.Contains(body, "eu-cluster"), strings.Contains(body, fleet.ErrConnectionUnreachable.Error()), strings.Contains(body, "Platform default")})
}

func TestFleetEditPage_should_show_the_backend_and_its_health(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu-cluster", "tok-1")
	p.setHealth(t, id, "credentials")
	fleetID := p.fleetOn(t, "on-connection", &id)

	// Act
	_, body := tfGet(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/fleets/"+idString(fleetID))

	// Assert
	assert.Equal(t,
		[]bool{true, true},
		[]bool{strings.Contains(body, "eu-cluster"), strings.Contains(body, fleet.ErrConnectionCredentials.Error())})
}

func TestFleetBackendsPage_should_show_each_connection_and_its_health(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu-cluster", "tok-1")
	p.setHealth(t, id, "tls")

	// Act
	_, body := tfGet(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/fleet/backends")

	// Assert
	assert.Equal(t,
		[]bool{true, true},
		[]bool{strings.Contains(body, "eu-cluster"), strings.Contains(body, fleet.ErrConnectionTLS.Error())})
}

func TestFleetCreate_should_save_the_chosen_connection(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu-cluster", "tok-1")

	// Act
	resp, body := tfPostForm(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/fleets",
		url.Values{"_csrf": {csrf}, "name": {"arena"}, "backend": {"plugin:demo"}, "connection_id": {idString(id)}})

	// Assert
	var stored *int64
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT connection_id FROM fleets WHERE project_id = $1 AND name = 'arena'`, p.a1).Scan(&stored))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	assert.Equal(t, id, *stored)
}

func TestFleetEdit_should_move_the_fleet_to_a_connection_and_back(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu-cluster", "tok-1")
	fleetID := p.fleetOn(t, "arena", nil)
	fleetURL := p.srv.URL + pathControlPanel + "/tenants/" + idString(p.tenantA) + "/projects/" + idString(p.a1) + "/fleets/" + idString(fleetID)
	stored := func() *int64 {
		var v *int64
		require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT connection_id FROM fleets WHERE id = $1`, fleetID).Scan(&v))
		return v
	}

	// Act
	to, _ := tfPostForm(t, c, fleetURL, url.Values{"_csrf": {csrf}, "name": {"arena"}, "connection_id": {idString(id)}})
	onConnection := stored()
	back, _ := tfPostForm(t, c, fleetURL, url.Values{"_csrf": {csrf}, "name": {"arena"}, "connection_id": {""}})

	// Assert
	assert.Equal(t,
		[]any{http.StatusSeeOther, id, http.StatusSeeOther, true},
		[]any{to.StatusCode, *onConnection, back.StatusCode, stored() == nil})
}

// The store reads the grant with no cache, so a move after the grant is
// removed fails with the fixed text and the fleet stays on its backend.
func TestFleetEdit_should_refuse_a_move_when_the_store_refuses_it(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu-cluster", "tok-1")
	fleetID := p.fleetOn(t, "arena", nil)
	_, err := p.raw.Exec(context.Background(), `DELETE FROM feature_grants WHERE tenant_id = $1 AND feature = 'fleet_connections'`, p.tenantA)
	require.NoError(t, err)
	fleetURL := p.srv.URL + pathControlPanel + "/tenants/" + idString(p.tenantA) + "/projects/" + idString(p.a1) + "/fleets/" + idString(fleetID)

	// Act
	resp, body := tfPostForm(t, c, fleetURL, url.Values{"_csrf": {csrf}, "name": {"arena"}, "connection_id": {idString(id)}})

	// Assert
	var stored *int64
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT connection_id FROM fleets WHERE id = $1`, fleetID).Scan(&stored))
	assert.Equal(t,
		[]any{http.StatusForbidden, true, true},
		[]any{resp.StatusCode, strings.Contains(body, "This fleet backend is not enabled for this Account Tenant."), stored == nil})
}

func TestFleetCreate_should_refuse_a_connection_of_another_project(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu-cluster", "tok-1")

	// Act: a fleet of a2 on the connection of a1.
	resp, _ := tfPostForm(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a2)+"/fleets",
		url.Values{"_csrf": {csrf}, "name": {"arena"}, "backend": {"plugin:demo"}, "connection_id": {idString(id)}})

	// Assert
	var n int
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT count(*) FROM fleets WHERE project_id = $1`, p.a2).Scan(&n))
	assert.Equal(t, []int{http.StatusUnprocessableEntity, 0}, []int{resp.StatusCode, n})
}

func TestAllocationsPage_should_list_each_connection_of_the_project(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	p.create(t, c, csrf, "eu-cluster", "tok-1")

	// Act
	_, body := tfGet(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/allocations")

	// Assert
	assert.Contains(t, body, "eu-cluster")
}

func TestAllocateForm_should_offer_a_fleet_on_a_connection(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu-cluster", "tok-1")
	p.fleetOn(t, "arena", &id)

	// Act
	_, body := tfGet(t, c, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/allocations/new")

	// Assert
	assert.Contains(t, body, `<option value="arena">arena (connection eu-cluster)</option>`)
}

const textConnectionsOffNote = "Fleet connections are not enabled for this Account Tenant."

// lockedFleetPanel is a panel whose tenant had the fleet_connections grant
// when it made a connection and a fleet on it, and does not have it now.
func lockedFleetPanel(t *testing.T) (connPanel, *http.Client, string, int64, int64) {
	t.Helper()
	p := newConnPanel(t, defaultConnOptions())
	owner, csrf := p.owner(t)
	id := p.create(t, owner, csrf, "eu-cluster", "tok-1")
	p.setHealth(t, id, "unreachable")
	fleetID := p.fleetOn(t, "arena", &id)
	// Warm the grant cache, so the pages must see the removal through it.
	tfGet(t, owner, p.url(p.tenantA, p.a1, ""))
	_, err := p.raw.Exec(context.Background(), `DELETE FROM feature_grants WHERE tenant_id = $1 AND feature = 'fleet_connections'`, p.tenantA)
	require.NoError(t, err)
	p.authz.InvalidateFeatureGrants(p.tenantA)
	return p, owner, csrf, id, fleetID
}

// Without the grant a fleet page names the connection of a fleet with the
// fixed note, and shows no health, no connection link and no choice.
func TestFleetPages_without_the_grant_should_name_the_connection_with_the_note_only(t *testing.T) {
	p, owner, _, id, fleetID := lockedFleetPanel(t)
	project := p.srv.URL + pathControlPanel + "/tenants/" + idString(p.tenantA) + "/projects/" + idString(p.a1)
	pages := map[string]string{
		"fleets":    project + "/fleets",
		"edit":      project + "/fleets/" + idString(fleetID),
		"new fleet": project + "/fleets/new",
	}
	named := map[string]bool{"fleets": true, "edit": true, "new fleet": false}

	for name, page := range pages {
		t.Run(name, func(t *testing.T) {
			// Act
			resp, body := tfGet(t, owner, page)

			// Assert
			assert.Equal(t,
				[]any{http.StatusOK, named[name], named[name], false, false, false},
				[]any{
					resp.StatusCode,
					strings.Contains(body, "eu-cluster"),
					strings.Contains(body, textConnectionsOffNote),
					strings.Contains(body, fleet.ErrConnectionUnreachable.Error()),
					strings.Contains(body, "/fleets/connections/"+idString(id)),
					strings.Contains(body, `name="connection_id"`),
				})
		})
	}
}

// Without the grant the allocation and backends pages show no connection.
func TestAllocationPages_without_the_grant_should_show_no_connection(t *testing.T) {
	p, owner, _, _, _ := lockedFleetPanel(t)
	tenant := p.srv.URL + pathControlPanel + "/tenants/" + idString(p.tenantA)
	pages := map[string]string{
		"allocations": tenant + "/projects/" + idString(p.a1) + "/allocations",
		"backends":    tenant + "/fleet/backends",
	}

	for name, page := range pages {
		t.Run(name, func(t *testing.T) {
			// Act
			resp, body := tfGet(t, owner, page)

			// Assert
			assert.Equal(t,
				[]any{http.StatusOK, false, false},
				[]any{resp.StatusCode, strings.Contains(body, "eu-cluster"), strings.Contains(body, fleet.ErrConnectionUnreachable.Error())})
		})
	}
}

// Without the grant a fleet on a connection cannot start, so the allocate
// form shows it as not available with the note.
func TestAllocateForm_without_the_grant_should_not_offer_a_fleet_on_a_connection(t *testing.T) {
	// Arrange
	p, owner, _, _, _ := lockedFleetPanel(t)

	// Act
	_, body := tfGet(t, owner, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/allocations/new")

	// Assert
	assert.Equal(t,
		[]bool{false, true},
		[]bool{strings.Contains(body, `<option value="arena">`), strings.Contains(body, `<option value="arena" disabled>arena — `+textConnectionsOffNote+`</option>`)})
}

// Without the grant a save of the edit form does not move the fleet.
func TestFleetEdit_without_the_grant_should_not_move_the_fleet(t *testing.T) {
	// Arrange
	p, owner, csrf, id, fleetID := lockedFleetPanel(t)

	// Act
	resp, _ := tfPostForm(t, owner, p.srv.URL+pathControlPanel+"/tenants/"+idString(p.tenantA)+"/projects/"+idString(p.a1)+"/fleets/"+idString(fleetID),
		url.Values{"_csrf": {csrf}, "name": {"arena"}, "connection_id": {""}})

	// Assert
	var stored *int64
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT connection_id FROM fleets WHERE id = $1`, fleetID).Scan(&stored))
	assert.Equal(t, []any{http.StatusSeeOther, id}, []any{resp.StatusCode, *stored})
}

// A plugin that is not in the list of the form is a mistake of the caller.
func TestConnectionRoutes_should_answer_422_for_a_plugin_not_in_the_list(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	form := createForm(csrf, "eu", "tok-1")
	form.Set("plugin", "<script>")
	cases := map[string]func() (*http.Response, string){
		"fields": func() (*http.Response, string) {
			return tfGet(t, c, p.url(p.tenantA, p.a1, "/new/form?plugin=%3Cscript%3E"))
		},
		"create": func() (*http.Response, string) { return tfPostForm(t, c, p.url(p.tenantA, p.a1, ""), form) },
	}

	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			resp, body := call()

			// Assert
			assert.Equal(t,
				[]any{http.StatusUnprocessableEntity, true, false, 0, 0},
				[]any{resp.StatusCode, strings.Contains(body, "Pick a plugin from the list."), strings.Contains(body, "<script>"), p.liveConnections(t), p.plugin.calls()})
		})
	}
}

func (p connPanel) fleetsURL(projectID int64, rest string) string {
	return p.srv.URL + pathControlPanel + "/tenants/" + idString(p.tenantA) + "/projects/" + idString(projectID) + "/fleets" + rest
}

// fleetRow is the stored name and connection of the fleet.
func (p connPanel) fleetRow(t *testing.T, id int64) (string, *int64) {
	t.Helper()
	var name string
	var conn *int64
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT name, connection_id FROM fleets WHERE id = $1`, id).Scan(&name, &conn))
	return name, conn
}

// A fleet change and a move are one write: a refused move changes nothing.
func TestFleetEdit_should_change_nothing_when_the_move_is_refused(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	owner, csrf := p.owner(t)
	id := p.create(t, owner, csrf, "eu-cluster", "tok-1")
	fleetID := p.fleetOn(t, "arena", nil)

	// Act: a fleet on a connection must not set the namespace key.
	resp, _ := tfPostForm(t, owner, p.fleetsURL(p.a1, "/"+idString(fleetID)), url.Values{
		"_csrf": {csrf}, "name": {"arena-renamed"}, "connection_id": {idString(id)},
		"config_key[]": {"namespace"}, "config_value[]": {"x"},
	})

	// Assert
	name, conn := p.fleetRow(t, fleetID)
	assert.Equal(t, []any{http.StatusConflict, "arena", (*int64)(nil)}, []any{resp.StatusCode, name, conn})
}

// A move to the platform default may set the namespace key in the same form.
func TestFleetEdit_should_move_to_the_default_and_set_a_namespace_key_in_one_form(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	owner, csrf := p.owner(t)
	id := p.create(t, owner, csrf, "eu-cluster", "tok-1")
	fleetID := p.fleetOn(t, "arena", &id)

	// Act
	resp, _ := tfPostForm(t, owner, p.fleetsURL(p.a1, "/"+idString(fleetID)), url.Values{
		"_csrf": {csrf}, "name": {"arena"}, "connection_id": {""}, "config_key[]": {"namespace"}, "config_value[]": {"x"},
	})

	// Assert
	_, conn := p.fleetRow(t, fleetID)
	assert.Equal(t, []any{http.StatusSeeOther, (*int64)(nil)}, []any{resp.StatusCode, conn})
}

// A post of a role with no connection read does not move the fleet.
func TestFleetEdit_by_a_role_without_the_connection_read_should_not_move_the_fleet(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	owner, csrf := p.owner(t)
	id := p.create(t, owner, csrf, "eu-cluster", "tok-1")
	fleetID := p.fleetOn(t, "arena", nil)
	_, err := p.raw.Exec(context.Background(),
		`DELETE FROM casbin_rule WHERE ptype = 'p' AND v0 = 'role:fleet_operator' AND v2 = 'project:*:fleet_connection'`)
	require.NoError(t, err)
	require.NoError(t, p.authz.ReloadPolicy())
	operator, opCSRF := p.user(t, "operator@example.com", p.tenantA, "admin", true)

	// Act
	tfPostForm(t, operator, p.fleetsURL(p.a1, "/"+idString(fleetID)), url.Values{"_csrf": {opCSRF}, "name": {"arena"}, "connection_id": {idString(id)}})

	// Assert
	_, conn := p.fleetRow(t, fleetID)
	assert.Nil(t, conn)
}

// Each connection_id that is not a choice of the edit form is a field error.
func TestFleetEdit_should_refuse_each_connection_that_is_not_a_choice(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	owner, csrf := p.owner(t)
	var otherPlugin int64
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`INSERT INTO fleet_connections (id, tenant_id, project_id, name, plugin) VALUES (nextval('fleet_connections_id_seq'), $1, $2, 'other-plugin', 'other') RETURNING id`,
		p.tenantA, p.a1).Scan(&otherPlugin))
	deleted := p.create(t, owner, csrf, "to-delete", "tok-D")
	resp, _ := tfPostForm(t, owner, p.url(p.tenantA, p.a1, "/"+idString(deleted)+"/delete"), url.Values{"_csrf": {csrf}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	fleetID := p.fleetOn(t, "arena", nil)
	cases := map[string]string{"other plugin": idString(otherPlugin), "deleted": idString(deleted), "not a number": "x", "missing": "999999"}

	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			resp, _ := tfPostForm(t, owner, p.fleetsURL(p.a1, "/"+idString(fleetID)), url.Values{"_csrf": {csrf}, "name": {"arena"}, "connection_id": {value}})

			// Assert
			_, conn := p.fleetRow(t, fleetID)
			assert.Equal(t, []any{http.StatusUnprocessableEntity, (*int64)(nil)}, []any{resp.StatusCode, conn})
		})
	}
}

// writeText is the fixed text of a write error as the page shows it.
func writeText(err error) string {
	text, _, _ := fleet.ConnectionWriteText(err)
	return html.EscapeString(text)
}

// fieldErrorHTML is the field error of the input of key, as the form shows it.
func fieldErrorHTML(key, text string) string {
	return `id="` + key + `-error">` + text + `</small>`
}

// A taken name is a field error on the name, refused before the plugin test.
func TestConnectionWrites_should_show_a_taken_name_next_to_the_name_with_no_plugin_call(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	p.create(t, c, csrf, "eu", "tok-1")
	us := p.create(t, c, csrf, "us", "tok-2")
	calls := p.plugin.calls()
	cases := map[string]func() (*http.Response, string){
		"create": func() (*http.Response, string) {
			return tfPostForm(t, c, p.url(p.tenantA, p.a1, ""), createForm(csrf, "eu", "tok-3"))
		},
		"change": func() (*http.Response, string) {
			return tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(us)), changeForm(csrf, 1, "eu"))
		},
	}

	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			resp, body := call()

			// Assert
			assert.Equal(t,
				[]any{http.StatusUnprocessableEntity, true, calls, "us", 2},
				[]any{resp.StatusCode, strings.Contains(body, fieldErrorHTML("name", fleet.ErrConnectionNameTaken.Error())), p.plugin.calls(), p.connName(t, us), p.liveConnections(t)})
		})
	}
}

// A value that the host refuses is shown next to its input, a secret input
// too, and the plugin is not called.
func TestCreateConnectionHandler_should_show_a_refused_value_next_to_its_input(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	cases := map[string]struct {
		input string
		value string
		key   string
	}{
		"secret": {"secret_token", strings.Repeat("t", 9000), "secret_token"},
		"url":    {"setting_api_url", "ftp://203.0.113.10", "setting_api_url"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			form := createForm(csrf, "eu-"+name, "tok-1")
			form.Set(tc.input, tc.value)

			// Act
			resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, ""), form)

			// Assert
			assert.Equal(t,
				[]any{http.StatusUnprocessableEntity, true, false, 0, 0},
				[]any{resp.StatusCode, strings.Contains(body, `id="`+tc.key+`-error">Field `), strings.Contains(body, strings.Repeat("t", 100)), p.plugin.calls(), p.liveConnections(t)})
		})
	}
}

// The test of the create form saves nothing and shows only the fixed text.
func TestTestConnectionValues_should_test_the_create_form_and_save_nothing(t *testing.T) {
	cases := map[string]struct {
		result fleet.TestResult
		status int
		text   string
	}{
		"passed": {fleet.TestResult{Reachable: true, CredentialsOK: true}, http.StatusOK, "The connection test passed. Nothing was saved."},
		"failed": {unreachable, http.StatusUnprocessableEntity, "The connection test did not pass. " + fleet.ErrConnectionUnreachable.Error()},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newConnPanel(t, defaultConnOptions())
			c, csrf := p.owner(t)
			p.plugin.setResult(tc.result)

			// Act
			resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/test"), createForm(csrf, "eu", "tok-TYPED"))

			// Assert
			token, _ := p.plugin.secrets()
			assert.Equal(t,
				[]any{tc.status, true, false, "tok-TYPED", 0},
				[]any{resp.StatusCode, strings.Contains(body, tc.text), strings.Contains(body, "tok-TYPED"), token, p.liveConnections(t)})
		})
	}
}

// A changed address needs each secret again: an empty secret input is a
// field error next to the secret, with no plugin call and no change, for
// "Test only" and for the save.
func TestChangeForm_with_a_changed_address_and_an_empty_secret_should_show_the_secret_error(t *testing.T) {
	cases := map[string]string{"test only": "/test-values", "save": ""}
	for name, rest := range cases {
		t.Run(name, func(t *testing.T) {
			p := newConnPanel(t, defaultConnOptions())
			c, csrf := p.owner(t)
			id := p.create(t, c, csrf, "eu", "tok-STORED")
			before, calls := p.connState(t, id), p.plugin.calls()
			form := changeForm(csrf, 1, "eu")
			form.Set("setting_api_url", "https://203.0.113.99")
			form.Set("secret_token", "")

			// Act
			resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+rest), form)

			// Assert
			assert.Equal(t,
				[]any{http.StatusUnprocessableEntity, true, false, calls, before},
				[]any{resp.StatusCode, strings.Contains(body, fieldErrorHTML("secret_token", "Field token: Enter this secret again, because a setting of the connection changed.")),
					strings.Contains(body, "tok-STORED"), p.plugin.calls(), p.connState(t, id)})
		})
	}
}

// The change form of a plugin with a secret field says that a change of a
// setting can ask for each secret again, and no longer shows the old help
// that named only a URL or a certificate.
func TestChangeForm_should_show_the_secret_help_and_not_the_old_address_help(t *testing.T) {
	// Arrange
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-1")

	// Act
	_, body := tfGet(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)))

	// Assert
	assert.Equal(t, []bool{true, false}, []bool{
		strings.Contains(body, "When you change a setting, the server can ask you to enter each secret again."),
		strings.Contains(body, "A change of an address (a URL or a certificate) needs each secret again."),
	})
}

// The test of the change form uses the typed values over the stored ones
// and changes nothing.
func TestTestConnectionValues_should_test_the_change_form_and_change_nothing(t *testing.T) {
	cases := map[string]struct {
		typed string
		want  string
	}{
		"typed secret": {"tok-NEW", "tok-NEW"},
		"empty secret": {"", "tok-STORED"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newConnPanel(t, defaultConnOptions())
			c, csrf := p.owner(t)
			id := p.create(t, c, csrf, "eu", "tok-STORED")
			before := p.connState(t, id)
			form := changeForm(csrf, 1, "renamed")
			form.Set("secret_token", tc.typed)

			// Act
			resp, body := tfPostForm(t, c, p.url(p.tenantA, p.a1, "/"+idString(id)+"/test-values"), form)

			// Assert
			token, _ := p.plugin.secrets()
			assert.Equal(t,
				[]any{http.StatusOK, true, false, false, tc.want, before},
				[]any{resp.StatusCode, strings.Contains(body, "The connection test passed. Nothing was saved."),
					strings.Contains(body, "tok-NEW"), strings.Contains(body, "tok-STORED"), token, p.connState(t, id)})
		})
	}
}
