//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/tenant"
)

// authIPBurst is the fixed per-IP auth bucket size. The token-route tests
// send more than this from one IP to prove that bucket no longer binds;
// they stay below the tier_0 token-route per-IP burst (50) and far below
// the tier_0 per-key bucket (250/s, burst 500).
const authIPBurst = int(ratelimit.AuthIPBurst)

// tinyTokenIPLimits makes the token-route per-IP limiter trip
// deterministically: burst 3, effectively no refill.
func tinyTokenIPLimits(tenant.Tier) ratelimit.Limits {
	return ratelimit.Limits{RatePerSecond: 0.001, Burst: 3}
}

// seedTenantWithPublishableKey mirrors seedTenantWithAPIKey but marks the
// key publishable (the type embedded in shipped game clients); the plain
// helper inherits the schema default, key_type='secret'.
func seedTenantWithPublishableKey(t *testing.T, pool *pgxpool.Pool, tier int16, token string) {
	t.Helper()
	ctx := context.Background()
	var tenantID, projectID int64
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO tenants (name, tier) VALUES ($1, $2) RETURNING id`,
		"tenant-"+token, tier).Scan(&tenantID))
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO projects (tenant_id, name) VALUES ($1, $2) RETURNING id`,
		tenantID, "project-"+token).Scan(&projectID))
	sum := sha256.Sum256([]byte(token))
	_, err := pool.Exec(ctx,
		`INSERT INTO api_keys (tenant_id, project_id, key_hash, key_type) VALUES ($1, $2, $3, 'publishable')`,
		tenantID, projectID, sum[:])
	require.NoError(t, err)
}

func TestAuthAnonymous_should_not_throttle_above_ip_burst(t *testing.T) {
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "anon-burst")
	srv := newServerForCluster(t, c)

	for i := range authIPBurst + 10 {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/anonymous", "anon-burst", nil)
		require.Equalf(t, http.StatusOK, resp.StatusCode, "request %d: %s", i+1, string(body))
	}
}

func TestAuthTokenRoutes_should_not_throttle_above_ip_burst(t *testing.T) {
	routes := []string{
		"/v1/auth/refresh",
		"/v1/auth/logout",
		"/v1/auth/custom-token",
	}
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "token-burst")
	srv := newServerForCluster(t, c)

	// authIPBurst+1 per route so even a single route wrongly remounted
	// under the fixed per-IP limiter overflows its bucket and fails here.
	for _, route := range routes {
		for i := range authIPBurst + 1 {
			resp, body := doJSON(t, http.MethodPost, srv.URL+route, "token-burst", map[string]string{})
			assert.NotEqualf(t, http.StatusTooManyRequests, resp.StatusCode,
				"%s request %d: %s", route, i+1, string(body))
		}
	}
}

func TestAuthTokenRoutes_should_throttle_publishable_keys_at_per_ip_limit(t *testing.T) {
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "tiny-pub")
	srv := newServerWithTokenIPLimits(t, c, tinyTokenIPLimits)

	for i := range 3 {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/anonymous", "tiny-pub", nil)
		require.Equalf(t, http.StatusOK, resp.StatusCode, "request %d: %s", i+1, string(body))
	}

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/anonymous", "tiny-pub", nil)
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.NotEmpty(t, resp.Header.Get("Retry-After"))
}

func TestAuthTokenRoutes_should_exempt_secret_keys_from_per_ip_limit(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "tiny-secret")
	srv := newServerWithTokenIPLimits(t, c, tinyTokenIPLimits)

	for i := range 10 {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/anonymous", "tiny-secret", nil)
		require.Equalf(t, http.StatusOK, resp.StatusCode, "request %d: %s", i+1, string(body))
	}
}

func TestAuthPasswordRoutes_should_throttle_above_ip_burst(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "password-burst")
	srv := newServerForCluster(t, c)

	// Drain the shared per-IP bucket with malformed logins; validation
	// rejects them before any bcrypt work, but each consumes a token.
	for i := range authIPBurst {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "password-burst", map[string]string{})
		require.NotEqualf(t, http.StatusTooManyRequests, resp.StatusCode, "request %d: %s", i+1, string(body))
	}

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "password-burst", map[string]string{})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)

	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "password-burst", map[string]string{})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)

	// Verify does bcrypt work, so it spends from the same bucket.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "password-burst", map[string]string{})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
}

// Link hashes a password, and an anonymous session is free to get. The
// route shares the fixed per-IP bucket of signup and login.
func TestAuthLink_should_throttle_above_ip_burst(t *testing.T) {
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "link-burst")
	srv := newServerForCluster(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "link-burst")
	link := func() int {
		resp, _ := linkEmail(t, srv.URL, "link-burst", tok, "not-an-email", "some-password-1")
		return resp.StatusCode
	}
	for i := range authIPBurst {
		require.NotEqualf(t, http.StatusTooManyRequests, link(), "request %d", i+1)
	}

	assert.Equal(t, http.StatusTooManyRequests, link())
}

// newAnonymousLimitServer starts a server that lets one source address make
// burst anonymous sign-ins for a tenant. The bucket does not refill during a
// test.
func newAnonymousLimitServer(t *testing.T, c *cluster, burst float64) *httptest.Server {
	t.Helper()
	srv, _ := newFullStackServerWith(t, c, func(d *httpapi.Deps) {
		d.AnonymousIPLimits = ratelimit.Limits{RatePerSecond: 0.001, Burst: burst}
	})
	return srv
}

func anonymousStatus(t *testing.T, srvURL, apiKey string) int {
	t.Helper()
	resp, _ := doJSON(t, http.MethodPost, srvURL+"/v1/auth/anonymous", apiKey, nil)
	return resp.StatusCode
}

func TestAuthAnonymous_should_refuse_a_sign_in_over_its_own_burst(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "anon-own")
	srv := newAnonymousLimitServer(t, c, 2)
	first := anonymousStatus(t, srv.URL, "anon-own")
	second := anonymousStatus(t, srv.URL, "anon-own")

	// Act
	third := anonymousStatus(t, srv.URL, "anon-own")

	// Assert
	assert.Equal(t, []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests}, []int{first, second, third})
}

func TestAuthAnonymous_should_not_refuse_a_refresh_from_an_address_over_the_burst(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "anon-refresh")
	srv := newAnonymousLimitServer(t, c, 1)
	_, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/anonymous", "anon-refresh", nil)
	var session struct {
		RefreshToken string `json:"refresh_token"`
	}
	require.NoError(t, json.Unmarshal(body, &session))
	require.Equal(t, http.StatusTooManyRequests, anonymousStatus(t, srv.URL, "anon-refresh"))

	// Act
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/refresh", "anon-refresh",
		map[string]string{"refresh_token": session.RefreshToken})

	// Assert
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
}

func TestAuthAnonymous_should_give_the_key_of_another_tenant_its_own_bucket(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "anon-tenant-one")
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "anon-tenant-two")
	srv := newAnonymousLimitServer(t, c, 1)
	anonymousStatus(t, srv.URL, "anon-tenant-one")
	require.Equal(t, http.StatusTooManyRequests, anonymousStatus(t, srv.URL, "anon-tenant-one"))

	// Act
	status := anonymousStatus(t, srv.URL, "anon-tenant-two")

	// Assert
	assert.Equal(t, http.StatusOK, status)
}

func TestAuthAnonymous_should_not_limit_a_secret_key(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "anon-secret")
	srv := newAnonymousLimitServer(t, c, 1)
	first := anonymousStatus(t, srv.URL, "anon-secret")

	// Act
	second := anonymousStatus(t, srv.URL, "anon-secret")

	// Assert
	assert.Equal(t, []int{http.StatusOK, http.StatusOK}, []int{first, second})
}

// newCodeMailServer starts a server that lets one source address send
// maxPerHour requests that can mail a code. It has its own limiter, so the
// servers of one test do not share buckets.
func newCodeMailServer(t *testing.T, c *cluster, maxPerHour int) (*httptest.Server, *mailer.Recorder) {
	t.Helper()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return newFullStackServerWith(t, c, func(d *httpapi.Deps) {
		d.Limiter = ratelimit.NewCacheLimiter(store)
		d.CodeMailIPMaxPerHour = maxPerHour
	})
}

// codeMailOps are the operations that can mail a code. Each sends a request
// that mails nothing, so only a limiter can answer 429. An empty profile
// change has no email and takes no token, so that one has an email: with the
// session of a player that has no password, the answer is 409.
var codeMailOps = map[string]func(t *testing.T, srvURL, apiKey, session string) int{
	"profile_email": func(t *testing.T, srvURL, apiKey, session string) int {
		return patchEmail(t, srvURL, apiKey, session, "new@example.com")
	},
	"signup": func(t *testing.T, srvURL, apiKey, _ string) int {
		resp, _ := doJSON(t, http.MethodPost, srvURL+"/v1/auth/signup", apiKey, map[string]string{})
		return resp.StatusCode
	},
	"password_reset": func(t *testing.T, srvURL, apiKey, _ string) int {
		resp, _ := doJSON(t, http.MethodPost, srvURL+"/v1/auth/password-reset", apiKey, map[string]string{})
		return resp.StatusCode
	},
	"verify_resend": func(t *testing.T, srvURL, apiKey, _ string) int {
		resp, _ := doJSON(t, http.MethodPost, srvURL+"/v1/auth/verify/resend", apiKey, map[string]string{})
		return resp.StatusCode
	},
	"link": func(t *testing.T, srvURL, apiKey, session string) int {
		resp, _ := authedReq(t, http.MethodPost, srvURL+"/v1/auth/link", apiKey, session, map[string]string{})
		return resp.StatusCode
	},
}

func signupStatus(t *testing.T, srvURL, apiKey, email string) int {
	t.Helper()
	resp, _ := doJSON(t, http.MethodPost, srvURL+"/v1/auth/signup", apiKey,
		map[string]string{"email": email, "password": "some-password-1"})
	return resp.StatusCode
}

func TestAuthCodeMail_should_refuse_the_third_request_and_mail_nothing_when_the_limit_is_two(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "code-mail-two")
	srv, rec := newCodeMailServer(t, c, 2)
	first := signupStatus(t, srv.URL, "code-mail-two", "one@example.com")
	second := signupStatus(t, srv.URL, "code-mail-two", "two@example.com")

	// Act
	third := signupStatus(t, srv.URL, "code-mail-two", "three@example.com")

	// Assert
	assert.Equal(t, []int{http.StatusAccepted, http.StatusAccepted, http.StatusTooManyRequests, 2},
		[]int{first, second, third, len(rec.Sent)})
}

func TestAuthCodeMail_should_not_refuse_a_login_from_an_address_over_the_limit(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "code-mail-login")
	srv, _ := newCodeMailServer(t, c, 1)
	codeMailOps["password_reset"](t, srv.URL, "code-mail-login", "")
	require.Equal(t, http.StatusTooManyRequests, codeMailOps["password_reset"](t, srv.URL, "code-mail-login", ""))

	// Act
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "code-mail-login",
		map[string]string{"email": "nobody@example.com", "password": "some-password-1"})

	// Assert
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))
}

func TestAuthCodeMail_should_share_one_bucket_between_the_operations_that_can_mail_a_code(t *testing.T) {
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "code-mail-shared")
	// Each operation is refused after another operation used the one token.
	tests := []struct{ first, second string }{
		{"password_reset", "signup"},
		{"signup", "password_reset"},
		{"signup", "verify_resend"},
		{"signup", "link"},
		{"signup", "profile_email"},
		{"profile_email", "signup"},
	}
	for _, tc := range tests {
		t.Run(tc.second+"_after_"+tc.first, func(t *testing.T) {
			// Arrange
			srv, _ := newCodeMailServer(t, c, 1)
			session := anonymousLogin(t, srv.URL, "code-mail-shared")
			require.NotEqual(t, http.StatusTooManyRequests, codeMailOps[tc.first](t, srv.URL, "code-mail-shared", session))

			// Act
			status := codeMailOps[tc.second](t, srv.URL, "code-mail-shared", session)

			// Assert
			assert.Equal(t, http.StatusTooManyRequests, status)
		})
	}
}

func TestAuthCodeMail_should_not_limit_a_secret_key(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "code-mail-secret")
	srv, _ := newCodeMailServer(t, c, 1)
	first := codeMailOps["password_reset"](t, srv.URL, "code-mail-secret", "")

	// Act
	second := codeMailOps["password_reset"](t, srv.URL, "code-mail-secret", "")

	// Assert
	assert.Equal(t, []int{http.StatusAccepted, http.StatusAccepted}, []int{first, second})
}

// passwordPlayers makes n players that have a password and returns their
// sessions. It uses its own server, which has no code-mail limit, so the
// setup takes no token from the server of the test.
func passwordPlayers(t *testing.T, c *cluster, apiKey string, n int) []string {
	t.Helper()
	srv, rec := newFullStackServer(t, c)
	sessions := make([]string, 0, n)
	for i := range n {
		email := fmt.Sprintf("player-%d@example.com", i)
		sessions = append(sessions, signupVerifiedPlayer(t, srv.URL, apiKey, rec, email, "some-password-1").AccessToken)
	}
	return sessions
}

func TestAuthCodeMail_should_refuse_a_profile_email_change_over_the_limit_and_mail_nothing_for_it(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "code-mail-profile")
	players := passwordPlayers(t, c, "code-mail-profile", 3)
	srv, rec := newCodeMailServer(t, c, 2)
	first := patchEmail(t, srv.URL, "code-mail-profile", players[0], "new-0@example.com")
	second := patchEmail(t, srv.URL, "code-mail-profile", players[1], "new-1@example.com")

	// Act
	third := patchEmail(t, srv.URL, "code-mail-profile", players[2], "new-2@example.com")

	// Assert
	assert.Equal(t, []int{http.StatusAccepted, http.StatusAccepted, http.StatusTooManyRequests, 2},
		[]int{first, second, third, len(rec.Sent)})
}

func TestAuthCodeMail_should_not_count_a_profile_change_that_has_no_email(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "code-mail-name")
	srv, rec := newCodeMailServer(t, c, 1)
	session, playerID := anonymousLoginWithID(t, srv.URL, "code-mail-name")
	linkPlayerAccount(t, c, playerID)
	first, _ := patchDisplayName(t, srv.URL, "code-mail-name", session, "Nova Fox")
	second, _ := patchDisplayName(t, srv.URL, "code-mail-name", session, "Nova Wolf")

	// Act
	signup := signupStatus(t, srv.URL, "code-mail-name", "one@example.com")

	// Assert
	assert.Equal(t, []int{http.StatusNoContent, http.StatusNoContent, http.StatusAccepted, 1},
		[]int{first.StatusCode, second.StatusCode, signup, len(rec.Sent)})
}

func TestAuthCodeMail_should_count_a_profile_email_change_in_the_bucket_of_signup(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "code-mail-both")
	players := passwordPlayers(t, c, "code-mail-both", 1)
	srv, _ := newCodeMailServer(t, c, 2)
	signup := signupStatus(t, srv.URL, "code-mail-both", "one@example.com")
	change := patchEmail(t, srv.URL, "code-mail-both", players[0], "new@example.com")

	// Act
	last := signupStatus(t, srv.URL, "code-mail-both", "two@example.com")

	// Assert
	assert.Equal(t, []int{http.StatusAccepted, http.StatusAccepted, http.StatusTooManyRequests},
		[]int{signup, change, last})
}

func TestAuthCodeMail_should_not_limit_a_profile_email_change_when_the_setting_is_zero(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithPublishableKey(t, c.bootstrapPool, 0, "code-mail-zero")
	players := passwordPlayers(t, c, "code-mail-zero", 2)
	srv, rec := newCodeMailServer(t, c, 0)
	first := patchEmail(t, srv.URL, "code-mail-zero", players[0], "new-0@example.com")

	// Act
	second := patchEmail(t, srv.URL, "code-mail-zero", players[1], "new-1@example.com")

	// Assert
	assert.Equal(t, []int{http.StatusAccepted, http.StatusAccepted, 2}, []int{first, second, len(rec.Sent)})
}

func TestAuthCodeMail_should_not_limit_a_profile_email_change_with_a_secret_key(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "code-mail-profile-secret")
	srv, _ := newCodeMailServer(t, c, 1)
	session := anonymousLogin(t, srv.URL, "code-mail-profile-secret")
	first := codeMailOps["profile_email"](t, srv.URL, "code-mail-profile-secret", session)

	// Act
	second := codeMailOps["profile_email"](t, srv.URL, "code-mail-profile-secret", session)

	// Assert: 409, because the player has no password.
	assert.Equal(t, []int{http.StatusConflict, http.StatusConflict}, []int{first, second})
}
