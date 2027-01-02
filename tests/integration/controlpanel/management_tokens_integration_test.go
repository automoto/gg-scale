//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
)

type tokenPanel struct {
	srv      *httptest.Server
	raw      *pgxpool.Pool
	authz    *rbac.Authorizer
	tenantID int64
	project  int64
}

// newTokenPanel mounts the control panel with the management API feature set
// to enabled and a limit of two active tokens for each project.
func newTokenPanel(t *testing.T, enabled bool) tokenPanel {
	t.Helper()
	return newTokenPanelWithFleet(t, enabled, false)
}

// newTokenPanelWithFleet is newTokenPanel with the fleet server switch set.
func newTokenPanelWithFleet(t *testing.T, enabled, fleetEnabled bool) tokenPanel {
	t.Helper()
	return newTokenPanelWithPlugins(t, enabled, fleetEnabled, nil)
}

// newTokenPanelWithPlugins is newTokenPanelWithFleet with the project plugins
// of the server (FLEET_PROJECT_PLUGINS).
func newTokenPanelWithPlugins(t *testing.T, enabled, fleetEnabled bool, plugins []string) tokenPanel {
	t.Helper()
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()
	p := tokenPanel{raw: raw}
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('management') RETURNING id`).Scan(&p.tenantID))
	p.project = createLeaderboardProject(t, raw, p.tenantID, "game")

	var err error
	p.authz, err = rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(p.authz.Close)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	credCipher, err := secretseal.Load(ctx, plainStore(t, pool), "")
	require.NoError(t, err)

	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Mailer: noopMailer, RBAC: p.authz, CredentialCipher: credCipher,
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
		Config: controlpanel.Config{
			Mount: true, ManagementAPIEnabled: enabled, FleetEnabled: fleetEnabled, FleetProjectPlugins: plugins,
			ManagementMaxExpiryDays: 90, ManagementMaxProjectTokens: 2,
		},
	}))
	p.srv = httptest.NewServer(root)
	t.Cleanup(p.srv.Close)
	return p
}

// member creates a user with a membership role in the tenant and signs in.
func (p tokenPanel) member(t *testing.T, email, role string) (*http.Client, string, int64) {
	t.Helper()
	id := createVerifiedUser(t, p.raw, email)
	addMembership(t, p.raw, p.authz, id, p.tenantID, role)
	c, csrf := loginAsAdmin(t, p.srv, p.raw, id, email)
	return c, csrf, id
}

// addMembership makes the user a member of the tenant, as an accepted invite
// does: the team row and the Casbin role.
func addMembership(t *testing.T, raw *pgxpool.Pool, authz *rbac.Authorizer, userID, tenantID int64, role string) {
	t.Helper()
	_, err := raw.Exec(context.Background(),
		`INSERT INTO control_panel_memberships (control_panel_user_id, tenant_id, role) VALUES ($1, $2, $3)`, userID, tenantID, role)
	require.NoError(t, err)
	require.NoError(t, authz.SetControlPanelMembershipRole(userID, tenantID, role))
}

func (p tokenPanel) tokensURL() string {
	return p.srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(p.tenantID, 10) +
		"/projects/" + strconv.FormatInt(p.project, 10) + "/management-tokens"
}

func (p tokenPanel) create(t *testing.T, c *http.Client, csrf string, extra url.Values) (*http.Response, string) {
	t.Helper()
	form := url.Values{"_csrf": {csrf}, "label": {"agent"}, "days": {"30"}}
	for k, v := range extra {
		form[k] = v
	}
	return tfPostForm(t, c, p.tokensURL(), form)
}

func (p tokenPanel) tokenCount(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM management_tokens WHERE project_id = $1`, p.project).Scan(&n))
	return n
}

func TestManagementTokens_owner_creates_token_and_sees_it_once(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	resp, body := p.create(t, c, csrf, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "ggm_")
}

func TestManagementTokens_should_refuse_days_above_maximum(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	resp, _ := p.create(t, c, csrf, url.Values{"days": {"91"}})

	assert.Equal(t, []int{http.StatusUnprocessableEntity, 0}, []int{resp.StatusCode, p.tokenCount(t)})
}

func TestManagementTokens_should_refuse_create_at_token_limit(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")
	p.create(t, c, csrf, nil)
	p.create(t, c, csrf, nil)

	resp, _ := p.create(t, c, csrf, nil)

	assert.Equal(t, []int{http.StatusConflict, 2}, []int{resp.StatusCode, p.tokenCount(t)})
}

// dropAdminPair takes the Casbin pair (obj, any action) away from tenant
// admins.
func (p tokenPanel) dropAdminPair(t *testing.T, obj string) {
	t.Helper()
	_, err := p.raw.Exec(context.Background(),
		`DELETE FROM casbin_rule WHERE ptype = 'p' AND v0 = 'role:tenant_admin' AND v2 = $1`, obj)
	require.NoError(t, err)
	require.NoError(t, p.authz.ReloadPolicy())
}

func TestManagementTokens_should_refuse_a_disabled_option_on_post(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "admin@example.com", "admin")
	p.dropAdminPair(t, "api_key:publishable")

	resp, _ := p.create(t, c, csrf, url.Values{"access_keys": {"write"}})

	assert.Equal(t, []int{http.StatusForbidden, 0}, []int{resp.StatusCode, p.tokenCount(t)})
}

func TestManagementTokens_page_should_show_the_role_reason_for_a_disabled_option(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, _ := p.member(t, "admin@example.com", "admin")
	p.dropAdminPair(t, "api_key:publishable")

	_, body := tfGet(t, c, p.tokensURL())

	assert.Contains(t, body, "Your role does not allow this.")
}

func (p tokenPanel) onlyTokenScopes(t *testing.T) []string {
	t.Helper()
	var scopes []string
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT scopes FROM management_tokens WHERE project_id = $1`, p.project).Scan(&scopes))
	return scopes
}

var checkedRadio = regexp.MustCompile(`name="(access_[a-z_]+)" value="([a-z]+)"[^>]*checked`)

// checkedAccess returns the access_<resource> values that the form in body
// sends as it is.
func checkedAccess(body string) url.Values {
	out := url.Values{}
	for _, m := range checkedRadio.FindAllStringSubmatch(body, -1) {
		out.Set(m[1], m[2])
	}
	return out
}

func TestManagementTokens_default_form_should_make_a_read_only_token(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")
	_, page := tfGet(t, c, p.tokensURL())

	p.create(t, c, csrf, checkedAccess(page))

	// The fleets row is turned off on this server, and the tenant has no
	// fleet_connections grant, so their reads are not given.
	want := slices.DeleteFunc(managementtoken.ReadScopes(), gatedRead)
	assert.ElementsMatch(t, want, p.onlyTokenScopes(t))
}

// gatedRead reports whether s is the read scope of a row that the test
// tenants cannot use: the fleets row without the switch or grant, and the
// fleet connections row without its grant.
func gatedRead(s string) bool {
	return s == managementtoken.ScopeFleetRead || s == managementtoken.ScopeFleetConnectionsRead
}

// grant gives the tenant of the panel each feature.
func (p tokenPanel) grant(t *testing.T, features ...string) {
	t.Helper()
	for _, f := range features {
		_, err := p.raw.Exec(context.Background(), `INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES ($1, $2, true)`, p.tenantID, f)
		require.NoError(t, err)
	}
}

// The row follows the rule of the API routes of the scope: the fleet switch,
// a project plugin on the server, and both the dedicated_servers and the
// fleet_connections grants.
func TestManagementTokens_fleet_connections_row_should_give_its_read_with_the_switch_the_plugins_and_both_grants(t *testing.T) {
	p := newTokenPanelWithPlugins(t, true, true, []string{"agones"})
	p.grant(t, "dedicated_servers", "fleet_connections")
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	p.create(t, c, csrf, url.Values{"access_fleet_connections": {"read"}})

	assert.ElementsMatch(t, []string{managementtoken.ScopeFleetConnectionsRead}, p.onlyTokenScopes(t))
}

func TestManagementTokens_fleet_connections_row_should_refuse_its_read_when_one_condition_is_missing(t *testing.T) {
	cases := []struct {
		name         string
		fleetEnabled bool
		plugins      []string
		grants       []string
	}{
		{"fleet switch off", false, []string{"agones"}, []string{"dedicated_servers", "fleet_connections"}},
		{"no project plugin", true, nil, []string{"dedicated_servers", "fleet_connections"}},
		{"no dedicated_servers grant", true, []string{"agones"}, []string{"fleet_connections"}},
		{"no fleet_connections grant", true, []string{"agones"}, []string{"dedicated_servers"}},
	}
	forms := map[string]url.Values{
		"read":     {"access_fleet_connections": {"read"}},
		"test box": {"risky": {managementtoken.ScopeFleetConnectionsTest}},
	}
	for _, tc := range cases {
		for formName, form := range forms {
			t.Run(tc.name+" "+formName, func(t *testing.T) {
				p := newTokenPanelWithPlugins(t, true, tc.fleetEnabled, tc.plugins)
				p.grant(t, tc.grants...)
				c, csrf, _ := p.member(t, "owner@example.com", "owner")

				resp, _ := p.create(t, c, csrf, form)

				assert.Equal(t, []int{http.StatusForbidden, 0}, []int{resp.StatusCode, p.tokenCount(t)})
			})
		}
	}
}

// The test box gives fleet_connections:test alone: the token can test a
// connection without reading the list.
func TestManagementTokens_fleet_connections_test_box_should_give_the_test_scope_alone(t *testing.T) {
	p := newTokenPanelWithPlugins(t, true, true, []string{"agones"})
	p.grant(t, "dedicated_servers", "fleet_connections")
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	p.create(t, c, csrf, url.Values{"access_fleet_connections": {"none"}, "risky": {managementtoken.ScopeFleetConnectionsTest}})

	assert.ElementsMatch(t, []string{managementtoken.ScopeFleetConnectionsTest}, p.onlyTokenScopes(t))
}

func TestManagementTokens_fleets_row_should_give_fleet_read_with_the_switch_and_the_grant(t *testing.T) {
	p := newTokenPanelWithFleet(t, true, true)
	_, err := p.raw.Exec(context.Background(), `INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES ($1, 'dedicated_servers', true)`, p.tenantID)
	require.NoError(t, err)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")
	_, page := tfGet(t, c, p.tokensURL())

	p.create(t, c, csrf, checkedAccess(page))

	// The tenant has no fleet_connections grant, so that row gives nothing.
	want := slices.DeleteFunc(managementtoken.ReadScopes(), func(s string) bool { return s == managementtoken.ScopeFleetConnectionsRead })
	assert.ElementsMatch(t, want, p.onlyTokenScopes(t))
}

func TestManagementTokens_write_row_should_give_its_read_and_write_scopes(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	p.create(t, c, csrf, url.Values{"access_config": {"write"}, "access_keys": {"read"}})

	assert.ElementsMatch(t, []string{"config:read", "config:write", "origins:write", "keys:read"}, p.onlyTokenScopes(t))
}

var likeLink = regexp.MustCompile(`href="([^"]*)"[^>]*>New token like this<`)

func TestManagementTokens_new_token_like_this_should_fill_the_same_access(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")
	access := url.Values{"access_config": {"write"}, "access_leaderboards": {"none"}, "access_keys": {"read"}, "access_matchmaking": {"none"}, "access_players": {"none"}, "access_limits": {"none"}, "access_fleets": {"none"}, "access_fleet_connections": {"none"}}
	p.create(t, c, csrf, access)
	_, list := tfGet(t, c, p.tokensURL())
	m := likeLink.FindStringSubmatch(list)
	require.NotNil(t, m, list)

	_, body := tfGet(t, c, p.srv.URL+html.UnescapeString(m[1]))

	assert.Equal(t, access, checkedAccess(body))
}

func TestManagementTokens_list_should_count_scopes_the_creator_lost(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "admin@example.com", "admin")
	p.create(t, c, csrf, url.Values{"access_config": {"write"}, "access_keys": {"write"}})
	p.dropAdminPair(t, "project:*:config")

	_, body := tfGet(t, c, p.tokensURL())

	assert.Contains(t, body, "2 permissions inactive: creator lost access")
}

// A token made before players:invite needed players:pii has the scope, but
// each invite call is refused. The list names that cause, not the creator.
func TestManagementTokens_list_should_name_a_missing_request_scope(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")
	p.create(t, c, csrf, url.Values{"access_players": {"read"}, "risky": {managementtoken.ScopePlayersPII, managementtoken.ScopePlayersInvite}})
	_, err := p.raw.Exec(context.Background(), `UPDATE management_tokens SET scopes = array_remove(scopes, $1) WHERE project_id = $2`,
		managementtoken.ScopePlayersPII, p.project)
	require.NoError(t, err)

	_, body := tfGet(t, c, p.tokensURL())

	assert.Equal(t, []bool{true, false}, []bool{
		strings.Contains(body, "players:invite inactive: the token does not have players:pii"),
		strings.Contains(body, "creator lost access"),
	})
}

func TestManagementTokens_should_refuse_an_unknown_access_value(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	resp, _ := p.create(t, c, csrf, url.Values{"access_config": {"admin"}})

	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestManagementTokens_should_refuse_a_normal_scope_as_risky(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	resp, _ := p.create(t, c, csrf, url.Values{"risky": {"config:write"}})

	assert.Equal(t, []int{http.StatusForbidden, 0}, []int{resp.StatusCode, p.tokenCount(t)})
}

func TestManagementTokens_created_page_should_show_the_access_in_words(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	_, body := p.create(t, c, csrf, url.Values{"access_leaderboards": {"write"}})

	assert.Contains(t, body, "Access: Leaderboards: read and write")
}

func TestManagementTokens_member_gets_403_on_page_and_create(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "member@example.com", "member")

	getResp, _ := tfGet(t, c, p.tokensURL())
	postResp, _ := p.create(t, c, csrf, nil)

	assert.Equal(t, []int{http.StatusForbidden, http.StatusForbidden}, []int{getResp.StatusCode, postResp.StatusCode})
}

func TestManagementTokens_page_is_hidden_when_feature_is_off(t *testing.T) {
	p := newTokenPanel(t, false)
	c, _, _ := p.member(t, "owner@example.com", "owner")

	resp, _ := tfGet(t, c, p.tokensURL())

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestManagementTokens_page_has_management_tokens_title(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, _ := p.member(t, "owner@example.com", "owner")

	_, body := tfGet(t, c, p.tokensURL())

	assert.Contains(t, body, "<title>Management tokens — GG Scale</title>")
}

func TestManagementTokens_old_mcp_tokens_url_returns_404(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, _ := p.member(t, "owner@example.com", "owner")
	oldURL := strings.TrimSuffix(p.tokensURL(), "/management-tokens") + "/mcp-tokens"

	resp, _ := tfGet(t, c, oldURL)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestManagementTokens_create_writes_management_token_audit_action(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, ownerID := p.member(t, "owner@example.com", "owner")

	p.create(t, c, csrf, nil)

	var n int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE action = 'management_token.create' AND actor_user_id = $1`, ownerID).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestManagementTokens_revoke_writes_management_token_audit_action(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, ownerID := p.member(t, "owner@example.com", "owner")
	p.create(t, c, csrf, nil)
	id := p.onlyTokenID(t)

	tfPostForm(t, c, p.tokensURL()+"/"+strconv.FormatInt(id, 10)+"/revoke", url.Values{"_csrf": {csrf}})

	var n int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE action = 'management_token.revoke' AND actor_user_id = $1`, ownerID).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestManagementTokens_platform_admin_token_has_one_project_and_listed_scopes(t *testing.T) {
	p := newTokenPanel(t, true)
	id := createPlatformAdminUser(t, p.raw, "pa@example.com")
	require.NoError(t, p.authz.ReloadPolicy())
	c, csrf := loginAsAdmin(t, p.srv, p.raw, id, "pa@example.com")

	resp, _ := p.create(t, c, csrf, url.Values{
		"access_config": {"write"}, "access_leaderboards": {"write"}, "access_keys": {"write"}, "access_matchmaking": {"read"}, "access_players": {"read"}, "access_limits": {"read"}})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var projectID int64
	var scopes []string
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT project_id, scopes FROM management_tokens WHERE created_by_user_id = $1`, id).Scan(&projectID, &scopes))
	assert.Equal(t, p.project, projectID)
	reads := slices.DeleteFunc(managementtoken.ReadScopes(), gatedRead)
	assert.ElementsMatch(t, append([]string{"config:write", "leaderboards:write", "keys:create", "keys:write", "origins:write"}, reads...), scopes)
}

func TestMatchmakerQueue_admin_can_open_queue_but_not_fleets(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()
	var tenantID int64
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('mm') RETURNING id`).Scan(&tenantID))
	project := createLeaderboardProject(t, raw, tenantID, "game")
	authz, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authz.Close)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	credCipher, err := secretseal.Load(ctx, plainStore(t, pool), "")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Mailer: noopMailer, RBAC: authz, CredentialCipher: credCipher,
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
		Config: controlpanel.Config{Mount: true, FleetEnabled: true},
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	id := createVerifiedUser(t, raw, "admin@example.com")
	addMembership(t, raw, authz, id, tenantID, "admin")
	c, _ := loginAsAdmin(t, srv, raw, id, "admin@example.com")
	base := srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(project, 10)

	codes := []int{}
	for _, page := range []string{"/matchmaker", "/fleets", "/allocations"} {
		resp, _ := tfGet(t, c, base+page)
		codes = append(codes, resp.StatusCode)
	}

	assert.Equal(t, []int{http.StatusOK, http.StatusForbidden, http.StatusForbidden}, codes)
}

func (p tokenPanel) onlyTokenID(t *testing.T) int64 {
	t.Helper()
	var id int64
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT id FROM management_tokens`).Scan(&id))
	return id
}

func (p tokenPanel) revoked(t *testing.T, id int64) bool {
	t.Helper()
	var revoked bool
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT revoked_at IS NOT NULL FROM management_tokens WHERE id = $1`, id).Scan(&revoked))
	return revoked
}

func TestManagementTokens_non_creator_without_secret_key_pair_cannot_revoke(t *testing.T) {
	p := newTokenPanel(t, true)
	owner, ownerCSRF, _ := p.member(t, "owner@example.com", "owner")
	p.create(t, owner, ownerCSRF, nil)
	id := p.onlyTokenID(t)
	admin, adminCSRF, _ := p.member(t, "admin@example.com", "admin")
	p.dropAdminPair(t, "api_key:secret")

	resp, _ := tfPostForm(t, admin, p.tokensURL()+"/"+strconv.FormatInt(id, 10)+"/revoke", url.Values{"_csrf": {adminCSRF}})

	assert.Equal(t, []any{http.StatusForbidden, false}, []any{resp.StatusCode, p.revoked(t, id)})
}

func TestManagementTokens_creator_can_revoke_own_token_without_secret_key_pair(t *testing.T) {
	p := newTokenPanel(t, true)
	admin, csrf, _ := p.member(t, "admin@example.com", "admin")
	p.create(t, admin, csrf, nil)
	id := p.onlyTokenID(t)
	p.dropAdminPair(t, "api_key:secret")

	resp, _ := tfPostForm(t, admin, p.tokensURL()+"/"+strconv.FormatInt(id, 10)+"/revoke", url.Values{"_csrf": {csrf}})

	assert.Equal(t, []any{http.StatusSeeOther, true}, []any{resp.StatusCode, p.revoked(t, id)})
}

func TestManagementTokens_list_hides_tokens_expired_over_30_days(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, ownerID := p.member(t, "owner@example.com", "owner")
	_, err := p.raw.Exec(context.Background(), `
		INSERT INTO management_tokens (tenant_id, project_id, created_by_user_id, label, token_hash, token_hint, expires_at) VALUES
		  ($1, $2, $3, 'recently-expired', '\x01'::bytea, 'aaaa', now() - interval '1 day'),
		  ($1, $2, $3, 'long-expired',     '\x02'::bytea, 'bbbb', now() - interval '31 days')`,
		p.tenantID, p.project, ownerID)
	require.NoError(t, err)

	_, body := tfGet(t, c, p.tokensURL())

	assert.Equal(t, []bool{true, false},
		[]bool{strings.Contains(body, "recently-expired"), strings.Contains(body, "long-expired")})
}

func TestAPIKeys_dashboard_label_and_features_should_write_audit_rows_as_the_user(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, ownerID := p.member(t, "owner@example.com", "owner")
	var keyID int64
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`INSERT INTO api_keys (tenant_id, project_id, key_hash, key_type, label, scopes)
		 VALUES ($1, $2, sha256('k'::bytea), 'publishable', 'old', '{matchmaker,fleet}') RETURNING id`, p.tenantID, p.project).Scan(&keyID))
	base := p.srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(p.tenantID, 10) + "/api-keys/" + strconv.FormatInt(keyID, 10)

	tfPostForm(t, c, base+"/label", url.Values{"_csrf": {csrf}, "label": {"renamed"}})
	tfPostForm(t, c, base+"/features", url.Values{"_csrf": {csrf}, "scopes": {"matchmaker"}})

	var label string
	var scopes []string
	var audited int
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT label, scopes FROM api_keys WHERE id = $1`, keyID).Scan(&label, &scopes))
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE actor_user_id = $1 AND target = $2
		 AND action IN ('control_panel.api_key.relabel', 'control_panel.api_key.scope_revoke')`, ownerID, strconv.FormatInt(keyID, 10)).Scan(&audited))
	assert.Equal(t, []any{"renamed", []string{"matchmaker"}, 2}, []any{label, scopes, audited})
}

func TestManagementTokens_should_refuse_a_risky_scope_the_creator_cannot_give(t *testing.T) {
	cases := map[string]string{
		managementtoken.ScopePlayersPII: "project:*:players",
		managementtoken.ScopeKeysSecret: "api_key:secret",
	}
	for scope, object := range cases {
		t.Run(scope, func(t *testing.T) {
			p := newTokenPanel(t, true)
			c, csrf, _ := p.member(t, "admin@example.com", "admin")
			p.dropAdminPair(t, object)

			resp, body := p.create(t, c, csrf, url.Values{"risky": {scope}})

			assert.Equal(t, []any{http.StatusForbidden, true, 0},
				[]any{resp.StatusCode, strings.Contains(body, `"`+scope+`"`), p.tokenCount(t)})
		})
	}
}

// A risky scope with a Needs is refused without the read access of its row,
// and given with it.
func TestManagementTokens_risky_scope_should_need_its_read_access(t *testing.T) {
	cases := map[string]struct {
		field, need string
		risky, want []string
		fleet       bool
	}{
		"players:pii": {"access_players", "Players", []string{managementtoken.ScopePlayersPII},
			[]string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersPII}, false},
		"keys": {"access_keys", "API keys", []string{managementtoken.ScopeKeysRevoke, managementtoken.ScopeKeysSecret},
			[]string{managementtoken.ScopeKeysRead, managementtoken.ScopeKeysRevoke, managementtoken.ScopeKeysSecret}, false},
		"players:invite": {"access_players", "Players", []string{managementtoken.ScopePlayersPII, managementtoken.ScopePlayersInvite},
			[]string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersPII, managementtoken.ScopePlayersInvite}, false},
		"allocations:write": {"access_fleets", "Fleets", []string{managementtoken.ScopeAllocationsWrite},
			[]string{managementtoken.ScopeFleetRead, managementtoken.ScopeAllocationsWrite}, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var p tokenPanel
			if c.fleet {
				p = newFleetTokenPanel(t)
			} else {
				p = newTokenPanel(t, true)
			}
			client, csrf, _ := p.member(t, "owner@example.com", "owner")

			refused, body := p.create(t, client, csrf, url.Values{"label": {"keep-me"}, c.field: {"none"}, "risky": c.risky})
			countAfterRefuse := p.tokenCount(t)
			given, _ := p.create(t, client, csrf, url.Values{c.field: {"read"}, "risky": c.risky})

			assert.Equal(t, []any{http.StatusUnprocessableEntity, true, true, false, 0, http.StatusOK, c.want}, []any{refused.StatusCode,
				strings.Contains(body, "Needs read access to "+c.need+". Give that access or uncheck the box."),
				strings.Contains(body, `value="keep-me"`), strings.Contains(body, "A link checked risky access"), countAfterRefuse,
				given.StatusCode, p.onlyTokenScopes(t)})
		})
	}
}

// The invite answers can show whether an address belongs to a player, so
// players:invite needs players:pii.
func TestManagementTokens_players_invite_should_need_players_pii(t *testing.T) {
	p := newTokenPanel(t, true)
	client, csrf, _ := p.member(t, "owner@example.com", "owner")

	refused, body := p.create(t, client, csrf, url.Values{"access_players": {"read"}, "risky": {managementtoken.ScopePlayersInvite}})
	countAfterRefuse := p.tokenCount(t)
	given, _ := p.create(t, client, csrf, url.Values{"access_players": {"read"},
		"risky": {managementtoken.ScopePlayersInvite, managementtoken.ScopePlayersPII}})

	assert.Equal(t, []any{http.StatusUnprocessableEntity, true, 0, http.StatusOK,
		[]string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersInvite, managementtoken.ScopePlayersPII}},
		[]any{refused.StatusCode, strings.Contains(body, "Needs access to player email and display name. Give that access or uncheck the box."),
			countAfterRefuse, given.StatusCode, p.onlyTokenScopes(t)})
}

func TestManagementTokens_page_should_show_the_invite_box_with_its_dependencies(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, _ := p.member(t, "owner@example.com", "owner")

	_, body := tfGet(t, c, p.tokensURL())

	assert.Contains(t, body, "Needs read access to Players and access to player email and display name")
}

func TestManagementTokens_page_should_show_the_pii_box_with_its_dependency(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, _ := p.member(t, "owner@example.com", "owner")

	_, body := tfGet(t, c, p.tokensURL())

	pii, _ := managementtoken.Scope(managementtoken.ScopePlayersPII)
	assert.Contains(t, body, pii.Label)
	assert.Contains(t, body, "Needs read access to Players")
}

func TestManagementTokens_page_should_warn_when_a_link_checks_a_risky_box(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, _ := p.member(t, "owner@example.com", "owner")

	_, withLink := tfGet(t, c, p.tokensURL()+"?access_players=read&risky="+managementtoken.ScopePlayersPII)
	_, plain := tfGet(t, c, p.tokensURL())

	assert.Equal(t, []bool{true, false}, []bool{strings.Contains(withLink, "A link checked risky access"), strings.Contains(plain, "A link checked risky access")})
}

func TestProjectLimits_dashboard_writes_should_save_and_audit_the_user(t *testing.T) {
	// Arrange
	p := newTokenPanel(t, true)
	c, csrf, ownerID := p.member(t, "owner@example.com", "owner")
	base := p.srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(p.tenantID, 10) + "/rate-limits/projects/" + strconv.FormatInt(p.project, 10)

	// Act
	tfPostForm(t, c, base+"/storage", url.Values{"_csrf": {csrf}, "max_value_mb": {"0.5"}})
	tfPostForm(t, c, base+"/invites", url.Values{"_csrf": {csrf}, "inviter_per_hour": {"5"}, "domain_per_day": {"7"}})

	// Assert
	var bytes int64
	var overrides int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT max_value_bytes FROM storage_limits WHERE tenant_id = $1 AND project_id = $2`, p.tenantID, p.project).Scan(&bytes))
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM rate_limit_overrides WHERE tenant_id = $1 AND project_id = $2`, p.tenantID, p.project).Scan(&overrides))
	var audited int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE actor_user_id = $1 AND target = $2
		 AND action IN ('control_panel.storage_limit.set', 'control_panel.rate_limit.set')`, ownerID, strconv.FormatInt(p.project, 10)).Scan(&audited))
	assert.Equal(t, []any{int64(524288), 2, 2}, []any{bytes, overrides, audited})
}

func TestManagementTokens_page_should_show_the_key_risky_boxes_in_the_risky_group(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, _ := p.member(t, "owner@example.com", "owner")

	_, body := tfGet(t, c, p.tokensURL())

	group := strings.Index(body, "Risky access")
	revoke := strings.Index(body, "Revoke API keys. Cannot be undone; a game that uses the key stops.")
	secret := strings.Index(body, "Create secret API keys. The key value is returned to the token user.")
	assert.Equal(t, []bool{true, true, true}, []bool{group >= 0 && revoke > group, secret > group, strings.Contains(body, "Needs read access to API keys")})
}

func TestManagementTokens_should_give_steam_write_only_when_checked(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	resp, _ := p.create(t, c, csrf, url.Values{"risky": {managementtoken.ScopeSteamWrite}})

	assert.Equal(t, []any{http.StatusOK, []string{managementtoken.ScopeSteamWrite}}, []any{resp.StatusCode, p.onlyTokenScopes(t)})
}

func newFleetTokenPanel(t *testing.T) tokenPanel {
	t.Helper()
	p := newTokenPanelWithFleet(t, true, true)
	_, err := p.raw.Exec(context.Background(), `INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES ($1, 'dedicated_servers', true)`, p.tenantID)
	require.NoError(t, err)
	return p
}

func TestManagementTokens_should_refuse_allocations_write_when_the_fleet_switch_is_off(t *testing.T) {
	p := newTokenPanelWithFleet(t, true, false)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")

	resp, _ := p.create(t, c, csrf, url.Values{"risky": {managementtoken.ScopeAllocationsWrite}})

	assert.Equal(t, []any{http.StatusForbidden, 0}, []any{resp.StatusCode, p.tokenCount(t)})
}

func TestAPIKeys_dashboard_should_return_422_for_a_bidi_label(t *testing.T) {
	p := newTokenPanel(t, true)
	c, csrf, _ := p.member(t, "owner@example.com", "owner")
	var keyID int64
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`INSERT INTO api_keys (tenant_id, project_id, key_hash, key_type, label, scopes)
		 VALUES ($1, $2, sha256('k'::bytea), 'publishable', 'old', '{matchmaker}') RETURNING id`, p.tenantID, p.project).Scan(&keyID))
	tenantBase := p.srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(p.tenantID, 10) + "/api-keys"

	relabel, _ := tfPostForm(t, c, tenantBase+"/"+strconv.FormatInt(keyID, 10)+"/label", url.Values{"_csrf": {csrf}, "label": {"a\u202eb"}})
	create, _ := tfPostForm(t, c, tenantBase, url.Values{"_csrf": {csrf}, "label": {"a\u202eb"}, "key_type": {"publishable"}, "project_id": {strconv.FormatInt(p.project, 10)}})

	var label string
	var bidi int
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT label FROM api_keys WHERE id = $1`, keyID).Scan(&label))
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT count(*) FROM api_keys WHERE label LIKE '%' || chr(8238) || '%'`).Scan(&bidi))
	assert.Equal(t, []any{422, 422, "old", 0}, []any{relabel.StatusCode, create.StatusCode, label, bidi})
}

func TestTenantCreate_should_refuse_a_bidi_key_label_and_accept_a_normal_one(t *testing.T) {
	p := newTokenPanel(t, true)
	adminID := createPlatformAdminUser(t, p.raw, "root@example.com")
	c, csrf := loginAsAdmin(t, p.srv, p.raw, adminID, "root@example.com")
	form := func(name, label string) url.Values {
		return url.Values{"_csrf": {csrf}, "tenant_name": {name}, "project_name": {"game"}, "label": {label}}
	}

	bad, _ := tfPostForm(t, c, p.srv.URL+pathControlPanel+"/tenants", form("bidi-co", "a\u202eb"))
	good, _ := tfPostForm(t, c, p.srv.URL+pathControlPanel+"/tenants", form("good-co", "bootstrap"))

	var tenants int
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT count(*) FROM tenants WHERE name IN ('bidi-co', 'good-co')`).Scan(&tenants))
	assert.Equal(t, []int{http.StatusUnprocessableEntity, http.StatusOK, 1}, []int{bad.StatusCode, good.StatusCode, tenants})
}

func TestKeyRevealPages_should_send_no_store(t *testing.T) {
	keysURL := func(p tokenPanel) string {
		return p.srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(p.tenantID, 10) + "/api-keys"
	}
	newKey := func(keyType string) func(t *testing.T, p tokenPanel) (*http.Response, string) {
		return func(t *testing.T, p tokenPanel) (*http.Response, string) {
			c, csrf, _ := p.member(t, "owner@example.com", "owner")
			return tfPostForm(t, c, keysURL(p), url.Values{"_csrf": {csrf}, "label": {"k"}, "key_type": {keyType}, "project_id": {strconv.FormatInt(p.project, 10)}})
		}
	}
	tests := []struct {
		name   string
		prefix string
		post   func(t *testing.T, p tokenPanel) (*http.Response, string)
	}{
		{"secret api key", "ggs_", newKey("secret")},
		{"publishable api key", "ggp_", newKey("publishable")},
		{"tenant create", "ggs_", func(t *testing.T, p tokenPanel) (*http.Response, string) {
			adminID := createPlatformAdminUser(t, p.raw, "root@example.com")
			c, csrf := loginAsAdmin(t, p.srv, p.raw, adminID, "root@example.com")
			return tfPostForm(t, c, p.srv.URL+pathControlPanel+"/tenants",
				url.Values{"_csrf": {csrf}, "tenant_name": {"reveal-co"}, "project_name": {"game"}, "label": {"bootstrap"}})
		}},
		// The tenant create result is swapped into this page.
		{"new tenant page", `id="signup-result"`, func(t *testing.T, p tokenPanel) (*http.Response, string) {
			adminID := createPlatformAdminUser(t, p.raw, "root@example.com")
			c, _ := loginAsAdmin(t, p.srv, p.raw, adminID, "root@example.com")
			resp, err := c.Get(p.srv.URL + pathControlPanel + "/tenants/new")
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			return resp, string(body)
		}},
		{"management token", "ggm_", func(t *testing.T, p tokenPanel) (*http.Response, string) {
			c, csrf, _ := p.member(t, "owner@example.com", "owner")
			return p.create(t, c, csrf, nil)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			p := newTokenPanel(t, true)

			// Act
			resp, body := tt.post(t, p)

			// Assert
			assert.Equal(t, []any{true, "no-store"}, []any{strings.Contains(body, tt.prefix), resp.Header.Get("Cache-Control")})
		})
	}
}

func TestManagementTokens_should_show_the_active_token_behind_many_expired_ones(t *testing.T) {
	p := newTokenPanel(t, true)
	c, _, id := p.member(t, "owner@example.com", "owner")
	insert := `INSERT INTO management_tokens (tenant_id, project_id, created_by_user_id, label, token_hash, token_hint, scopes, expires_at)
		SELECT $1, $2, $3, $4 || n, sha256(($4 || n)::bytea), 'hint', '{}', now() + $5::interval FROM generate_series(1, $6::int) n`
	_, err := p.raw.Exec(context.Background(), insert, p.tenantID, p.project, id, "still-works-", "1 day", 1)
	require.NoError(t, err)
	_, err = p.raw.Exec(context.Background(), insert, p.tenantID, p.project, id, "ended-", "-1 day", 100)
	require.NoError(t, err)

	resp, err := c.Get(p.tokensURL())

	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Contains(t, string(body), "still-works-1")
}
