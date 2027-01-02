//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/rbac"
)

const releasePagePath = pathControlPanel + "/admin/fleet-release"

// releaseWorld is the control panel with an operator release and two
// tenants, A (project a1) and B (project b1). A row of plugin:gone has a
// backend that this server does not run, so no backend can stop it.
type releaseWorld struct {
	srv              *httptest.Server
	raw              *pgxpool.Pool
	authz            *rbac.Authorizer
	tenantA, tenantB int64
	a1, b1           int64
	rows             int
}

// newReleaseWorld starts the world with backend as the platform default
// backend (plugin:demo).
func newReleaseWorld(t *testing.T, backend fleet.Backend, opts fleet.OperatorReleaseOptions) *releaseWorld {
	t.Helper()
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()
	w := &releaseWorld{raw: raw}
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('tenant-a') RETURNING id`).Scan(&w.tenantA))
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('tenant-b') RETURNING id`).Scan(&w.tenantB))
	w.a1 = createLeaderboardProject(t, raw, w.tenantA, "a1")
	w.b1 = createLeaderboardProject(t, raw, w.tenantB, "b1")
	for _, tenant := range []int64{w.tenantA, w.tenantB} {
		for _, f := range []string{"dedicated_servers", "fleet_plugin_backend"} {
			_, err := raw.Exec(ctx, `INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES ($1, $2, true)`, tenant, f)
			require.NoError(t, err)
		}
	}
	var err error
	w.authz, err = rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(w.authz.Close)
	store := fleet.NewPostgresStore(pool)
	store.Grants = w.authz
	fleets := fleet.NewPostgresFleetStore(pool, nil)
	fleets.Grants = w.authz
	mgr := fleet.NewManager(store, fleets, backend, fleet.ManagerOptions{Grants: w.authz})
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Mailer: noopMailer, RBAC: w.authz, Fleet: mgr,
		OperatorRelease:  fleet.NewOperatorRelease(pool, mgr, opts),
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
		Config: controlpanel.Config{Mount: true, FleetEnabled: true},
	}))
	w.srv = httptest.NewServer(root)
	t.Cleanup(w.srv.Close)
	return w
}

// row stores a ready allocation of the project on backend with the count of
// failed stops, and returns its id.
func (w *releaseWorld) row(t *testing.T, tenant, project int64, backend string, failures int) int64 {
	t.Helper()
	ctx := context.Background()
	w.rows++
	var fleetID, id int64
	require.NoError(t, w.raw.QueryRow(ctx,
		`INSERT INTO fleets (tenant_id, project_id, name, backend) VALUES ($1, $2, $3, $4) RETURNING id`,
		tenant, project, "fleet-"+idString(int64(w.rows)), backend).Scan(&fleetID))
	require.NoError(t, w.raw.QueryRow(ctx,
		`INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, stop_failures)
		 VALUES ($1, $2, $3, $4, 'ref-secret-host', 'ready', $5) RETURNING id`,
		tenant, project, fleetID, backend, failures).Scan(&id))
	return id
}

// state is the status of the row and whether it is released.
func (w *releaseWorld) state(t *testing.T, id int64) string {
	t.Helper()
	var s string
	require.NoError(t, w.raw.QueryRow(context.Background(),
		`SELECT status::text || ' ' || (released_at IS NOT NULL) FROM game_server_allocations WHERE id = $1`, id).Scan(&s))
	return s
}

// released reports whether the row is released.
func (w *releaseWorld) released(t *testing.T, id int64) bool {
	t.Helper()
	return strings.HasSuffix(w.state(t, id), " true")
}

func (w *releaseWorld) audits(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, w.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE action = 'fleet.allocation.operator_release'`).Scan(&n))
	return n
}

func (w *releaseWorld) admin(t *testing.T) (*http.Client, string, int64) {
	t.Helper()
	return w.namedAdmin(t, "padmin@example.com")
}

// namedAdmin signs in a new platform admin with email.
func (w *releaseWorld) namedAdmin(t *testing.T, email string) (*http.Client, string, int64) {
	t.Helper()
	id := createPlatformAdminUser(t, w.raw, email)
	require.NoError(t, w.authz.ReloadPolicy())
	c := signedInBrowser(t, w.srv.URL, email)
	return c, latestCSRF(t, w.raw, id), id
}

// releaseText is the fixed text of a release error.
func releaseText(err error) string {
	text, _, _ := fleet.ReleaseErrorText(err)
	return text
}

func (w *releaseWorld) url(tenant, alloc string) string {
	return w.srv.URL + releasePagePath + "/tenants/" + tenant + "/allocations/" + alloc
}

// releaseURL is the release URL of a row of tenant A.
func (w *releaseWorld) releaseURL(id int64) string {
	return w.url(idString(w.tenantA), idString(id))
}

// A member of the tenant, of any role, gets the answer of the other admin
// pages, with a valid CSRF token too, and the row stays live.
func TestOperatorRelease_should_refuse_each_non_admin_as_the_other_admin_pages(t *testing.T) {
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	cases := []struct {
		name     string
		role     string
		operator bool
	}{
		{"owner", "owner", false},
		{"admin", "admin", false},
		{"member", "member", false},
		{"fleet-operator", "admin", true},
		{"no-membership", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uid := createVerifiedUser(t, w.raw, tc.name+"@example.com")
			if tc.role != "" {
				addMembership(t, w.raw, w.authz, uid, w.tenantA, tc.role)
			}
			if tc.operator {
				require.NoError(t, w.authz.AddControlPanelRole(uid, w.tenantA, rbac.RoleFleetOperator))
			}
			c, csrf := loginAsAdmin(t, w.srv, w.raw, uid, tc.name+"@example.com")
			other, otherBody := tfPostForm(t, c, w.srv.URL+pathControlPanel+"/admin/users/"+idString(uid)+"/disable", url.Values{"_csrf": {csrf}})

			// Act
			page, pageBody := tfGet(t, c, w.srv.URL+releasePagePath)
			post, postBody := tfPostForm(t, c, w.releaseURL(id), url.Values{"_csrf": {csrf}})

			// Assert
			assert.Equal(t,
				[]any{http.StatusForbidden, otherBody, other.StatusCode, otherBody, false},
				[]any{page.StatusCode, pageBody, post.StatusCode, postBody, w.released(t, id)})
		})
	}
}

func TestOperatorRelease_should_refuse_a_post_with_no_csrf_token(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, _, _ := w.admin(t)

	// Act
	resp, _ := tfPostForm(t, c, w.releaseURL(id), url.Values{})

	// Assert
	assert.Equal(t, []any{http.StatusForbidden, false}, []any{resp.StatusCode, w.released(t, id)})
}

// A row that the platform default backend can stop is refused and stays.
func TestOperatorRelease_should_refuse_a_row_that_a_backend_can_stop(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:demo", 0)
	c, csrf, _ := w.admin(t)

	// Act
	resp, body := tfPostForm(t, c, w.releaseURL(id), url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t,
		[]any{http.StatusConflict, true, false},
		[]any{resp.StatusCode, strings.Contains(body, releaseText(fleet.ErrHostCanStop)), w.released(t, id)})
}

// A row of a backend that this server does not run is released, with an
// audit row that names the admin.
func TestOperatorRelease_should_release_a_row_that_no_backend_can_stop(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, csrf, adminID := w.admin(t)

	// Act
	resp, _ := tfPostForm(t, c, w.releaseURL(id), url.Values{"_csrf": {csrf}})

	// Assert
	var audits int
	require.NoError(t, w.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE action = 'fleet.allocation.operator_release' AND target = $1 AND actor_user_id = $2`,
		idString(id), adminID).Scan(&audits))
	assert.Equal(t, []any{http.StatusSeeOther, true, 1}, []any{resp.StatusCode, w.released(t, id), audits})
}

func TestOperatorRelease_should_answer_404_for_a_second_release_of_the_same_row(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, csrf, _ := w.admin(t)
	first, _ := tfPostForm(t, c, w.releaseURL(id), url.Values{"_csrf": {csrf}})
	require.Equal(t, http.StatusSeeOther, first.StatusCode)

	// Act
	second, _ := tfPostForm(t, c, w.releaseURL(id), url.Values{"_csrf": {csrf}})

	// Assert
	var audits int
	require.NoError(t, w.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE action = 'fleet.allocation.operator_release'`).Scan(&audits))
	assert.Equal(t, []any{http.StatusNotFound, 1}, []any{second.StatusCode, audits})
}

func TestOperatorRelease_should_answer_404_for_a_missing_row(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	c, csrf, _ := w.admin(t)

	// Act
	resp, _ := tfPostForm(t, c, w.releaseURL(999999), url.Values{"_csrf": {csrf}})

	// Assert
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// FLEET_RELEASE_CANDIDATES_MAX cuts the list.
func TestOperatorReleasePage_should_show_at_most_the_list_limit(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1})
	first := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	second := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, _, _ := w.admin(t)

	// Act
	resp, body := tfGet(t, c, w.srv.URL+releasePagePath)

	// Assert
	assert.Equal(t,
		[]any{http.StatusOK, true, false},
		[]any{resp.StatusCode, strings.Contains(body, "/allocations/"+idString(first)+`"`), strings.Contains(body, "/allocations/"+idString(second)+`"`)})
}

// The page shows the row with no backend reference, no address and no
// secret.
func TestOperatorReleasePage_should_show_no_backend_reference(t *testing.T) {
	// Arrange
	w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 10, CandidatesMax: 1000})
	id := w.row(t, w.tenantA, w.a1, "plugin:gone", 0)
	c, _, _ := w.admin(t)

	// Act
	_, body := tfGet(t, c, w.srv.URL+releasePagePath)

	// Assert
	assert.Equal(t,
		[]any{true, true, false},
		[]any{strings.Contains(body, "/allocations/"+idString(id)+`"`), strings.Contains(body, "backend_not_loaded"), strings.Contains(body, "ref-secret-host")})
}

// FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS: a row that a backend can stop
// is refused below the count; at the count, the release first runs one more
// normal stop, which works here, so the row ends as after a normal stop.
func TestOperatorRelease_should_use_the_failed_stop_threshold(t *testing.T) {
	cases := map[string]struct {
		failures int
		status   int
		stopped  bool
	}{
		"below the count": {1, http.StatusConflict, false},
		"at the count":    {2, http.StatusSeeOther, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := newReleaseWorld(t, panelPlugin{}, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 2, CandidatesMax: 1000})
			id := w.row(t, w.tenantA, w.a1, "plugin:demo", tc.failures)
			c, csrf, _ := w.admin(t)

			// Act
			resp, _ := tfPostForm(t, c, w.releaseURL(id), url.Values{"_csrf": {csrf}})

			// Assert
			var status string
			require.NoError(t, w.raw.QueryRow(context.Background(),
				`SELECT status::text FROM game_server_allocations WHERE id = $1`, id).Scan(&status))
			assert.Equal(t, []any{tc.status, tc.stopped}, []any{resp.StatusCode, status != "ready"})
		})
	}
}
