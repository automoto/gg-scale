//go:build integration

// e2e:bucket b

// Regression coverage for the security follow-up round (H5, H6, H13, H14, M5).
// Each test exercises a workflow that the original code would have failed
// — concurrent login lockout, CSRF rejection, RLS isolation, audit emission,
// and lifetime verification lockout.
package httpapi_test

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/tenant"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// newPlayersServerForCluster builds a router with the player site mounted.
// Used by H6 CSRF tests; the standard newServerForCluster doesn't enable
// players because most other tests don't need them.
func newPlayersServerForCluster(t *testing.T, c *cluster) *httptest.Server {
	t.Helper()
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	router := httpapi.NewRouter(httpapi.Deps{
		Version:               "v1",
		Commit:                "test",
		Pool:                  db.NewPool(c.appPool),
		Lookup:                tenant.NewSQLLookup(c.appPool),
		Limiter:               ratelimit.NewCacheLimiter(c.cache),
		Signer:                signer,
		Cache:                 c.cache,
		EmailVerifySigningKey: []byte(testEmailVerifySigningKey),
		ControlPanelCSRFKey:   []byte(testControlPanelCSRFKey),
		Players:               players.Config{Mount: true},
	})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return srv
}

// TestH14_ControlPanelLoginFailures_AreAtomicUnderConcurrency is the load-bearing
// assertion for the TOCTOU fix: ten concurrent failed logins must produce
// login_failures = 10, not some smaller number from racing read-then-writes.
func TestH14_ControlPanelLoginFailures_AreAtomicUnderConcurrency(t *testing.T) {
	c := startCluster(t)
	const email = "lockme@example.com"
	seedControlPanelUser(t, c, email, "correct-horse-battery-staple", false)
	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())

	const concurrent = 10
	var (
		wg          sync.WaitGroup
		seen401     atomic.Int64
		seenLocked  atomic.Int64
		seenOther   atomic.Int64
		clientReady = make(chan struct{})
	)
	var statuses sync.Map
	wg.Add(concurrent)
	for i := 0; i < concurrent; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-clientReady
			form := url.Values{"email": {email}, "password": {"wrong-password"}}
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/control-panel/login",
				strings.NewReader(form.Encode()))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, err := noRedirectClient().Do(req)
			if err != nil {
				seenOther.Add(1)
				statuses.Store(i, "err:"+err.Error())
				return
			}
			defer resp.Body.Close()
			statuses.Store(i, resp.StatusCode)
			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusSeeOther:
				// SeeOther is the redirect-to-login flash after a failed login.
				seen401.Add(1)
			case http.StatusForbidden, http.StatusTooManyRequests:
				seenLocked.Add(1)
			default:
				seenOther.Add(1)
			}
		}()
	}
	close(clientReady)
	wg.Wait()

	if t.Failed() {
		statuses.Range(func(k, v any) bool {
			t.Logf("attempt %v: %v", k, v)
			return true
		})
	}

	// All ten attempts must be accounted for; the SQL counter must reflect
	// every increment (zero lost to TOCTOU).
	var failures int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT login_failures FROM control_panel_users WHERE email = $1`, email).Scan(&failures))
	assert.Equal(t, concurrent, failures,
		"login_failures must equal concurrent attempts (got 401=%d locked=%d other=%d)",
		seen401.Load(), seenLocked.Load(), seenOther.Load())

	// The lockout threshold is 10 — once we've hit it the locked_until
	// column must be set.
	var lockedUntil *time.Time
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT locked_until FROM control_panel_users WHERE email = $1`, email).Scan(&lockedUntil))
	require.NotNil(t, lockedUntil)
	assert.True(t, lockedUntil.After(time.Now()), "locked_until must be in the future")
}

// TestH6_PlayerSitePOST_RejectsRequestWithoutCSRF proves the new double-submit
// middleware blocks anonymous form posts that don't carry the cookie/field.
func TestH6_PlayerSitePOST_RejectsRequestWithoutCSRF(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "csrf-h6")
	srv := newPlayersServerForCluster(t, c)

	form := url.Values{"email": {"someone@example.com"}, "password": {"hunter22"}}
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/v1/players/account/login",
		strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := noRedirectClient().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusForbidden, resp.StatusCode,
		"POST without csrf cookie/field must be rejected")
}

// TestH6_PlayerSitePOST_AcceptsRequestWithMatchingCSRF is the positive case:
// GET the page (cookie set + token rendered), POST back with both → 200/303.
func TestH6_PlayerSitePOST_AcceptsRequestWithMatchingCSRF(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "csrf-h6-ok")
	srv := newPlayersServerForCluster(t, c)

	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	loginPath := srv.URL + "/v1/players/account/login"
	getResp, err := client.Get(loginPath)
	require.NoError(t, err)
	body, _ := readAllString(getResp)
	getResp.Body.Close()
	require.Equal(t, http.StatusOK, getResp.StatusCode)
	csrf := extractCSRFFromForm(t, body)
	require.NotEmpty(t, csrf)

	form := url.Values{
		"_csrf":    {csrf},
		"email":    {"unknown@example.com"},
		"password": {"wrong"},
	}
	req, err := http.NewRequest(http.MethodPost, loginPath, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	// CSRF passes (no 403); credential check fails (401), proving we reached
	// the handler past the middleware.
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"unknown email with valid csrf reaches the handler → 401, not 403")
}

// TestH5_ControlPanelPlayers_AcrossTenants_IsolatedByRLS proves the H5 conversion
// from BootstrapQ to Q+WithTenant actually enforces tenant scoping at the RLS
// layer — even with a forged URL targeting the wrong tenant.
func TestH5_ControlPanelPlayers_AcrossTenants_IsolatedByRLS(t *testing.T) {
	c := startCluster(t)
	tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "h5-tenant-a")
	tenantB, projectB := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "h5-tenant-b")
	aliceID := seedControlPanelUser(t, c, "alice-h5@example.com", "correct-horse-battery-staple", false)
	bobID := seedControlPanelUser(t, c, "bob-h5@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, aliceID, tenantA, "owner")
	seedControlPanelMembership(t, c, bobID, tenantB, "owner")

	// Seed one player in each tenant.
	ctx := context.Background()
	var pidA, pidB int64
	require.NoError(t, c.bootstrapPool.QueryRow(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id, email)
		 VALUES ($1, $2, 'alice-player', 'alice-player@example.com') RETURNING id`,
		tenantA, projectA).Scan(&pidA))
	require.NoError(t, c.bootstrapPool.QueryRow(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id, email)
		 VALUES ($1, $2, 'bob-player', 'bob-player@example.com') RETURNING id`,
		tenantB, projectB).Scan(&pidB))

	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())

	// Alice signs in, then asks for tenant A's player list — should see alice-player.
	aliceCookie, _ := controlPanelLoginCookieAndCSRF(t, srv.URL, "alice-h5@example.com", "correct-horse-battery-staple")
	listPathA := srv.URL + "/v1/control-panel/tenants/" + strconv.FormatInt(tenantA, 10) +
		"/projects/" + strconv.FormatInt(projectA, 10) + "/players"
	// The players table puts a <wbr> before the "@" of each email.
	bodyA := strings.ReplaceAll(getWithCookie(t, listPathA, aliceCookie), "<wbr>", "")
	assert.Contains(t, bodyA, "alice-player@example.com")
	assert.NotContains(t, bodyA, "bob-player@example.com")

	// Forged URL: Alice tries to view tenant B's player directly. The
	// requireTenantAccess middleware rejects (403); RLS would also block
	// even if the middleware were bypassed.
	forgedPath := srv.URL + "/v1/control-panel/tenants/" + strconv.FormatInt(tenantB, 10) +
		"/projects/" + strconv.FormatInt(projectB, 10) + "/players/" + strconv.FormatInt(pidB, 10)
	forgedResp := getResponseWithCookie(t, forgedPath, aliceCookie)
	defer forgedResp.Body.Close()
	assert.NotEqual(t, http.StatusOK, forgedResp.StatusCode,
		"Alice must not be able to read tenant B's player; got %d", forgedResp.StatusCode)
}

// TestM5_APIKeyCreate_EmitsPlatformAuditRow proves the M5 audit expansion:
// every control panel API-key create writes a platform_audit_log row tagged with
// the actor and the action.
func TestM5_APIKeyCreate_EmitsPlatformAuditRow(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "m5-audit")
	ownerID := seedControlPanelUser(t, c, "owner-m5@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, ownerID, tenantID, "owner")

	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "owner-m5@example.com", "correct-horse-battery-staple")

	createURL := srv.URL + "/v1/control-panel/tenants/" + strconv.FormatInt(tenantID, 10) + "/api-keys"
	resp := postFormWithCookie(t, createURL, url.Values{
		"_csrf":    {csrf},
		"key_type": {"secret"},
		"label":    {"audit test key"},
	}, cookie)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "api key create should render the success page")

	var count int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log
		 WHERE action = 'control_panel.api_key.create'
		   AND actor_user_id = $1
		   AND (payload->>'tenant_id')::bigint = $2`,
		ownerID, tenantID).Scan(&count))
	assert.Equal(t, 1, count, "expected exactly one audit row for the api-key create action")
}

// TestM5_APIKeyRevoke_EmitsPlatformAuditRow covers the api-key revoke audit row.
func TestM5_APIKeyRevoke_EmitsPlatformAuditRow(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "m5-audit-revoke")
	ownerID := seedControlPanelUser(t, c, "owner-m5r@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, ownerID, tenantID, "owner")

	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "owner-m5r@example.com", "correct-horse-battery-staple")

	createResp := postFormWithCookie(t, srv.URL+"/v1/control-panel/tenants/"+strconv.FormatInt(tenantID, 10)+"/api-keys",
		url.Values{"_csrf": {csrf}, "key_type": {"secret"}, "label": {"to revoke"}}, cookie)
	createResp.Body.Close()

	var keyID int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT id FROM api_keys WHERE label = 'to revoke'`).Scan(&keyID))

	revokeURL := srv.URL + "/v1/control-panel/tenants/" + strconv.FormatInt(tenantID, 10) +
		"/api-keys/" + strconv.FormatInt(keyID, 10) + "/revoke"
	revokeResp := postFormWithCookie(t, revokeURL, url.Values{"_csrf": {csrf}}, cookie)
	revokeResp.Body.Close()

	var count int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log
		 WHERE action = 'control_panel.api_key.revoke'
		   AND actor_user_id = $1
		   AND target = $2`,
		ownerID, strconv.FormatInt(keyID, 10)).Scan(&count))
	assert.Equal(t, 1, count)
}

// TestH13_LifetimeLockout_SurvivesResend exercises the lifetime ceiling:
// an address one short of MaxLifetimeAttempts (simulating a long
// /resend → exhaust → /resend cycle) trips the lock on the next wrong
// code. Pre-staging the lifetime counter dodges the per-IP rate limiter,
// which would otherwise throttle a real burst of 20+ verify POSTs.
func TestH13_LifetimeLockout_SurvivesResend(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "h13-lockout")
	srv, rec := newFullStackServer(t, c)

	signupResp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "h13-lockout",
		map[string]string{"email": "h13@example.com", "password": "ridingtheh13bus"})
	require.Equal(t, http.StatusAccepted, signupResp.StatusCode)
	require.GreaterOrEqual(t, len(rec.Sent), 1)

	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE email_challenges
		 SET lifetime_attempts = $1,
		     attempts = 0
		 WHERE tenant_id = $2 AND email = 'h13@example.com'`,
		verifycode.MaxLifetimeAttempts-1, tenantID)
	require.NoError(t, err)

	verifyResp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "h13-lockout",
		map[string]string{"email": "h13@example.com", "code": wrongCode(latestVerifyCode(t, rec)), "password": "ridingtheh13bus"})
	require.Equal(t, http.StatusTooManyRequests, verifyResp.StatusCode, string(body))
	assert.Contains(t, string(body), "account locked")

	var locked *time.Time
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT locked_until FROM email_challenges
		 WHERE tenant_id = $1 AND email = 'h13@example.com'`, tenantID).Scan(&locked))
	require.NotNil(t, locked, "locked_until must be set once the lifetime cap is reached")
	assert.True(t, locked.After(time.Now()), "locked_until must be in the future")
	assert.True(t, locked.Before(time.Now().Add(verifycode.LockoutDuration+time.Minute)),
		"locked_until must be ~LockoutDuration in the future")
}

// readAllString reads the response body fully into a string.
func readAllString(resp *http.Response) (string, error) {
	defer resp.Body.Close()
	buf := make([]byte, 0, 4096)
	for {
		chunk := make([]byte, 4096)
		n, err := resp.Body.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if err != nil {
			if err.Error() == "EOF" {
				return string(buf), nil
			}
			return string(buf), nil
		}
	}
}

// getResponseWithCookie issues a GET and returns the response (caller closes
// the body). The standard getWithCookie helper reads + asserts 200; this
// variant lets callers assert non-200 outcomes.
func getResponseWithCookie(t *testing.T, url string, cookie *http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.AddCookie(cookie)
	resp, err := noRedirectClient().Do(req)
	require.NoError(t, err)
	return resp
}

func postControlPanelLogin(srvURL, email, password string) (int, error) {
	form := url.Values{"email": {email}, "password": {password}}
	req, err := http.NewRequest(http.MethodPost, srvURL+"/v1/control-panel/login", strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := noRedirectClient().Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func TestControlPanelLogin_should_stop_counting_once_locked(t *testing.T) {
	c := startCluster(t)
	const email = "lock-stops-count@example.com"
	seedControlPanelUser(t, c, email, "correct-horse-battery-staple", false)
	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())

	const concurrent = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range concurrent {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = postControlPanelLogin(srv.URL, email, "wrong-password")
		}()
	}
	close(start)
	wg.Wait()

	var failures int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT login_failures FROM control_panel_users WHERE email = $1`, email).Scan(&failures))
	assert.Equal(t, 10, failures)
}

func TestControlPanelLogin_should_accept_the_correct_password_at_nine_failures(t *testing.T) {
	c := startCluster(t)
	const email = "nine-failures@example.com"
	const password = "correct-horse-battery-staple"
	seedControlPanelUser(t, c, email, password, false)
	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE control_panel_users SET login_failures = 9 WHERE email = $1`, email)
	require.NoError(t, err)

	_, err = postControlPanelLogin(srv.URL, email, password)
	require.NoError(t, err)

	var failures int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT login_failures FROM control_panel_users WHERE email = $1`, email).Scan(&failures))
	assert.Equal(t, 0, failures)
}

func TestControlPanelLogin_should_reset_the_counter_when_the_client_disconnects_after_a_correct_password(t *testing.T) {
	c := startCluster(t)
	const email = "disconnect-after-login@example.com"
	const password = "correct-horse-battery-staple"
	seedControlPanelUser(t, c, email, password, false)
	// A slow hash keeps bcrypt running when the client disconnects, after the
	// attempt is counted and before the reset.
	slowHash, err := bcrypt.GenerateFromPassword([]byte(password), 13)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(context.Background(),
		`UPDATE control_panel_users SET password_hash = $1 WHERE email = $2`, slowHash, email)
	require.NoError(t, err)
	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	form := url.Values{"email": {email}, "password": {password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/control-panel/login", strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if resp, derr := noRedirectClient().Do(req); derr == nil {
		resp.Body.Close()
	}

	assert.Eventually(t, func() bool {
		var failures int
		qerr := c.bootstrapPool.QueryRow(context.Background(),
			`SELECT login_failures FROM control_panel_users WHERE email = $1`, email).Scan(&failures)
		return qerr == nil && failures == 0
	}, 30*time.Second, 100*time.Millisecond, "the counted attempt was not reset")
}
