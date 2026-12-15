//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/tenant"
)

// newControlPanelAndPlayerServer wires the control panel AND the player UI
// together so the cross-stack player-invite test can simulate the full
// invite-accept flow.
func newControlPanelAndPlayerServer(t *testing.T, c *cluster) (*httptest.Server, *mailer.Recorder) {
	return newControlPanelAndPlayerServerWithConfig(t, c, controlpanel.Config{
		Mount:    true,
		BaseURL:  "http://app.example.test",
		MailFrom: "no-reply@example.test",
	})
}

func newControlPanelAndPlayerServerWithConfig(t *testing.T, c *cluster, cfg controlpanel.Config) (*httptest.Server, *mailer.Recorder) {
	t.Helper()
	return newControlPanelAndPlayerServerWithLimiter(t, c, cfg, ratelimit.NewCacheLimiter(c.cache))
}

// newControlPanelAndPlayerServerWithLimiter is the WithConfig variant with an
// injectable rate limiter, for tests whose assertions must not depend on the
// per-IP limits (e.g. quota boundaries probed by many back-to-back calls).
func newControlPanelAndPlayerServerWithLimiter(t *testing.T, c *cluster, cfg controlpanel.Config, limiter ratelimit.Limiter) (*httptest.Server, *mailer.Recorder) {
	t.Helper()
	return newControlPanelAndPlayerServerWithDeps(t, c, cfg, limiter, func(*httpapi.Deps) {})
}

// newControlPanelAndPlayerServerWithDeps lets a test change the router deps
// before the server starts.
func newControlPanelAndPlayerServerWithDeps(t *testing.T, c *cluster, cfg controlpanel.Config, limiter ratelimit.Limiter, edit func(*httpapi.Deps)) (*httptest.Server, *mailer.Recorder) {
	t.Helper()
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	rec := &mailer.Recorder{}
	pool := db.NewPool(c.appPool)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)

	deps := httpapi.Deps{
		Version:               "v1",
		Commit:                "test",
		Pool:                  pool,
		Lookup:                tenant.NewSQLLookup(c.appPool),
		Limiter:               limiter,
		Signer:                signer,
		Cache:                 c.cache,
		Mailer:                rec,
		MailFrom:              "no-reply@example.test",
		EmailVerifySigningKey: []byte(testEmailVerifySigningKey),
		RBAC:                  authorizer,
		EnqueuePasswordReset: func(ctx context.Context, surface, email string) error {
			return jobs.SendPasswordResetEmail(ctx, jobs.PasswordResetDeps{
				Pool:     pool,
				Mailer:   rec,
				MailFrom: "no-reply@example.test",
				BaseURL:  cfg.BaseURL,
			}, surface, email)
		},
		ControlPanel:          cfg,
		ControlPanelBootstrap: controlpanel.DisabledBootstrap(),
		Players:               players.Config{Mount: true},
	}
	edit(&deps)
	srv := httptest.NewServer(httpapi.NewRouter(deps))
	t.Cleanup(srv.Close)
	return srv, rec
}

// TestPlayerInvite_rejects_project_belonging_to_other_tenant covers H2:
// a tenant-admin must not be able to create a player invite against a
// project that belongs to a DIFFERENT tenant by crafting the URL.
func TestPlayerInvite_rejects_project_belonging_to_other_tenant(t *testing.T) {
	c := startCluster(t)

	// Tenant A with project A — actor is admin here.
	tenantA, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-a")
	// Tenant B with project B — actor must NOT be able to invite into.
	_, projectB := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-b")

	adminID := seedControlPanelUser(t, c, "admin-a@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantA, "admin")

	srv, _ := newControlPanelAndPlayerServer(t, c)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin-a@example.com", "correct-horse-battery-staple")

	form := url.Values{"_csrf": {csrf}, "email": {"player@example.com"}}
	target := srv.URL + "/v1/control-panel/tenants/" + strconv.FormatInt(tenantA, 10) +
		"/projects/" + strconv.FormatInt(projectB, 10) + "/players/invite"

	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	// Pre-fix would have returned 303 redirect to "/players?flash=Invite sent…".
	// Post-fix it surfaces a 404 with the "project does not belong to this tenant" copy.
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "does not belong")

	// And no row was inserted.
	var count int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM player_invitations WHERE email = 'player@example.com'`).Scan(&count))
	assert.Equal(t, int64(0), count)
}

// TestPlayerInvite_happy_path_creates_account_and_logs_in covers H6:
// control panel admin invites a player; the magic-link URL in the email
// actually resolves (was a 404 pre-fix); accepting it creates the
// player, marks them verified, and issues a player session.
func TestPlayerInvite_happy_path_creates_account_and_logs_in(t *testing.T) {
	c := startCluster(t)
	tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-a")
	adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantA, "admin")

	srv, rec := newControlPanelAndPlayerServer(t, c)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")

	acceptResp := invitePlayerAndAccept(t, srv.URL, rec, cookie, csrf, tenantA, projectA, "newplayer@example.com", "playerpass1")

	// 5) Player row exists and is verified.
	var playerID int64
	var verifiedAt, disabledAt *string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT id, email_verified_at::text, disabled_at::text FROM project_players WHERE email = 'newplayer@example.com'`).
		Scan(&playerID, &verifiedAt, &disabledAt))
	assert.Greater(t, playerID, int64(0))
	assert.NotNil(t, verifiedAt)
	assert.Nil(t, disabledAt)

	// 6) Invitation row marked accepted.
	var accepted *string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT accepted_at::text FROM player_invitations WHERE email = 'newplayer@example.com'`).Scan(&accepted))
	assert.NotNil(t, accepted)

	// 7) Global account session cookie was issued (invites now sign the
	// invitee into their gg-scale account, not a per-project session).
	var sawSession bool
	for _, ck := range acceptResp.Cookies() {
		if ck.Name == "ggscale_account_session" {
			sawSession = true
		}
	}
	assert.True(t, sawSession, "expected ggscale_account_session cookie after accept")

	// 8) The player is linked to a verified global account.
	var linkedAccount *string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT player_account_id::text FROM project_players WHERE email = 'newplayer@example.com'`).Scan(&linkedAccount))
	require.NotNil(t, linkedAccount)
	var acctVerified *string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT email_verified_at::text FROM player_accounts WHERE email = 'newplayer@example.com'`).Scan(&acctVerified))
	assert.NotNil(t, acctVerified)
}

func TestPlayerInvite_accept_should_take_over_unverified_squatter_account(t *testing.T) {
	c := startCluster(t)
	tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-a")
	adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantA, "admin")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO player_accounts (email, password_hash) VALUES ('invitee@example.com', '\x01'::bytea)`)
	require.NoError(t, err)

	srv, rec := newControlPanelAndPlayerServer(t, c)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")
	invitePlayerAndAccept(t, srv.URL, rec, cookie, csrf, tenantA, projectA, "invitee@example.com", "playerpass1")

	var hash []byte
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT password_hash FROM player_accounts WHERE email = 'invitee@example.com' AND email_verified_at IS NOT NULL`).Scan(&hash))
	assert.NoError(t, bcrypt.CompareHashAndPassword(hash, []byte("playerpass1")),
		"the invitee's password must replace the squatter's")
}

// A pending email that /v1/auth/link put on an anonymous player was never
// proven. Accepting an invite for that email must not link the squatter's
// player into the invitee's account: the squatter's live session would then
// act as a player of that account (AUTH-1 family).
func TestPlayerInvite_should_not_link_a_squatted_pending_player(t *testing.T) {
	c := startCluster(t)
	tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-a")
	adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantA, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	tok, squatterID := anonymousLoginWithID(t, srv.URL, "key-a")
	resp, body := linkEmail(t, srv.URL, "key-a", tok, "victim@example.com", "attacker-password-1")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")

	invitePlayerAndAccept(t, srv.URL, rec, cookie, csrf, tenantA, projectA, "victim@example.com", "victim-password-1")

	var squatterAccount *string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT player_account_id::text FROM project_players WHERE id = $1`, squatterID).Scan(&squatterAccount))
	assert.Nil(t, squatterAccount, "the squatter's player was linked into the invitee's account")
}

// The squatter loses the email, but the invitee still gets a verified player
// linked to their account, so the fix does not turn into a denial of service.
func TestPlayerInvite_should_give_the_invitee_a_fresh_player_when_the_email_was_squatted(t *testing.T) {
	c := startCluster(t)
	tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-a")
	adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantA, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	tok, squatterID := anonymousLoginWithID(t, srv.URL, "key-a")
	resp, body := linkEmail(t, srv.URL, "key-a", tok, "victim@example.com", "attacker-password-1")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")

	invitePlayerAndAccept(t, srv.URL, rec, cookie, csrf, tenantA, projectA, "victim@example.com", "victim-password-1")

	var holderID int64
	var verified, linked bool
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT id, email_verified_at IS NOT NULL, player_account_id IS NOT NULL
		 FROM project_players WHERE project_id = $1 AND email = 'victim@example.com' AND deleted_at IS NULL`,
		projectA).Scan(&holderID, &verified, &linked))
	assert.Equal(t, []any{true, true, true}, []any{holderID != squatterID, verified, linked})
}

// A disabled player keeps its unverified address: an invite for it must not
// end in a fresh, enabled player, or the disable would no longer keep that
// person out.
func TestPlayerInvite_should_not_replace_a_disabled_player(t *testing.T) {
	c := startCluster(t)
	tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-a")
	adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantA, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	tok, disabledID := anonymousLoginWithID(t, srv.URL, "key-a")
	resp, body := linkEmail(t, srv.URL, "key-a", tok, "banned@example.com", "first-password-1")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET disabled_at = now() WHERE id = $1`, disabledID)
	require.NoError(t, err)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")

	resp = invitePlayerAndTryAccept(t, srv.URL, rec, cookie, csrf, tenantA, projectA, "banned@example.com", "second-password-2")

	var players, enabledWithEmail int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*), count(*) FILTER (WHERE email = 'banned@example.com' AND disabled_at IS NULL)
		 FROM project_players WHERE project_id = $1`, projectA).Scan(&players, &enabledWithEmail))
	assert.Equal(t, []int{http.StatusConflict, 1, 0}, []int{resp.StatusCode, players, enabledWithEmail})
}

// The common case: a player who verified their email in the game and then
// accepts an invite keeps the same player row (and its data). Only a
// never-proven email is detached.
func TestPlayerInvite_should_link_a_verified_player_in_place(t *testing.T) {
	c := startCluster(t)
	tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-a")
	adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantA, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	session := signupVerifiedPlayer(t, srv.URL, "key-a", rec, "owner@example.com", "owner-password-1")
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")

	invitePlayerAndAccept(t, srv.URL, rec, cookie, csrf, tenantA, projectA, "owner@example.com", "owner-password-1")

	var holderID int64
	var linked bool
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT id, player_account_id IS NOT NULL FROM project_players
		 WHERE project_id = $1 AND email = 'owner@example.com' AND deleted_at IS NULL`,
		projectA).Scan(&holderID, &linked))
	assert.Equal(t, []any{session.PlayerID, true}, []any{holderID, linked})
}

// invitePlayerAndAccept sends a control-panel player invite for email and
// accepts it through the magic link with password.
func invitePlayerAndAccept(t *testing.T, baseURL string, rec *mailer.Recorder, cookie *http.Cookie, csrf string, tenantID, projectID int64, email, password string) *http.Response {
	t.Helper()
	resp := invitePlayerAndTryAccept(t, baseURL, rec, cookie, csrf, tenantID, projectID, email, password)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	return resp
}

// invitePlayerAndTryAccept sends the invite and posts the accept form. It
// returns the accept response, whatever its status is.
func invitePlayerAndTryAccept(t *testing.T, baseURL string, rec *mailer.Recorder, cookie *http.Cookie, csrf string, tenantID, projectID int64, email, password string) *http.Response {
	t.Helper()
	// 1) Admin sends the invite.
	form := url.Values{"_csrf": {csrf}, "email": {email}}
	invitePath := baseURL + "/v1/control-panel/tenants/" + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectID, 10) + "/players/invite"
	req, err := http.NewRequest(http.MethodPost, invitePath, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	resp, err := noRedirectClient().Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.NotEmpty(t, rec.Sent)

	// 2) Extract the magic-link URL from the email body.
	body := rec.Sent[len(rec.Sent)-1].Body
	const marker = "/v1/players/p/"
	i := strings.Index(body, marker)
	require.GreaterOrEqual(t, i, 0, "email body should contain the player invite URL: %q", body)
	rest := body[i:]
	end := strings.IndexAny(rest, " \n\r\t")
	if end < 0 {
		end = len(rest)
	}
	linkPath := rest[:end]
	// The link is encoded as full URL; trim the scheme/host so we hit our test server.
	if idx := strings.Index(linkPath, marker); idx > 0 {
		linkPath = linkPath[idx:]
	}

	// 3) GET the invite-accept page (used to be 404 pre-fix). The same
	// request sets the CSRF cookie; harvest it for the POST below.
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	getClient := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	getResp, err := getClient.Get(baseURL + linkPath)
	require.NoError(t, err)
	getBody, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	require.Equal(t, http.StatusOK, getResp.StatusCode, string(getBody))
	require.Contains(t, string(getBody), email)

	// Pull the CSRF token out of the rendered hidden field.
	csrfToken := extractCSRFFromForm(t, string(getBody))

	// 4) POST the password to accept (with CSRF cookie + field).
	codeParam, err := url.ParseQuery(strings.SplitN(linkPath, "?", 2)[1])
	require.NoError(t, err)
	require.NotEmpty(t, codeParam.Get("code"))

	acceptForm := url.Values{
		"_csrf":    {csrfToken},
		"code":     {codeParam.Get("code")},
		"password": {password},
	}
	acceptPath := strings.SplitN(linkPath, "?", 2)[0]
	acceptReq, err := http.NewRequest(http.MethodPost, baseURL+acceptPath,
		strings.NewReader(acceptForm.Encode()))
	require.NoError(t, err)
	acceptReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	acceptClient := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	acceptResp, err := acceptClient.Do(acceptReq)
	require.NoError(t, err)
	acceptResp.Body.Close()
	return acceptResp
}

// csrfHiddenFieldRE matches the rendered `<input ... name="_csrf" value="…">`
// element in any of the player/control-panel templates. Used by integration
// tests that drive form posts and need to round-trip the CSRF token.
var csrfHiddenFieldRE = regexp.MustCompile(`name="_csrf"\s+value="([^"]+)"`)

func extractCSRFFromForm(t *testing.T, body string) string {
	t.Helper()
	m := csrfHiddenFieldRE.FindStringSubmatch(body)
	require.Len(t, m, 2, "expected _csrf hidden input in body")
	return m[1]
}
