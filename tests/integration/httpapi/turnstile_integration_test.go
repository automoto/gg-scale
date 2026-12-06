//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/automoto/gg-scale/internal/twofactor"
)

const turnstileTestHost = "app.example.test"

var dataActionRe = regexp.MustCompile(`data-action="([^"]+)"`)

func newTurnstileServer(t *testing.T, c *cluster, v *turnstile.Verifier, cipher *twofactor.Cipher) (*httptest.Server, *mailer.Recorder) {
	t.Helper()
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE platform_signup_config SET public_tenant_signup_enabled = true`)
	require.NoError(t, err)
	return newControlPanelAndPlayerServerWithDeps(t, c, controlpanel.Config{
		Mount: true, BaseURL: "http://" + turnstileTestHost, MailFrom: "no-reply@example.test",
	}, ratelimit.NewCacheLimiter(c.cache), func(d *httpapi.Deps) {
		d.Turnstile = v
		d.TwoFactor = cipher
	})
}

// fakeSiteverify passes every token and answers with the token as the action,
// so a post passes only when it sends the action its handler checks.
func fakeSiteverify(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true, "hostname": turnstileTestHost, "action": r.PostForm.Get("response"),
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// getTurnstileForm GETs a checked form page and returns its body and CSRF
// field (empty on the control panel forms, which have none).
func getTurnstileForm(t *testing.T, client *http.Client, target string) (string, string) {
	t.Helper()
	resp, err := client.Get(target)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), `class="cf-turnstile"`)
	require.Contains(t, resp.Header.Get("Content-Security-Policy"), turnstile.Origin)
	var csrf string
	if m := csrfFieldRe.FindStringSubmatch(string(body)); len(m) == 2 {
		csrf = m[1]
	}
	return string(body), csrf
}

// A post without a token fails before any call to Cloudflare, so these run
// offline.
func TestTurnstile_should_refuse_every_checked_form_without_a_token(t *testing.T) {
	c := startCluster(t)
	srv, rec := newTurnstileServer(t, c, turnstile.New("site-key", "secret", turnstileTestHost), nil)
	forms := []string{
		"/v1/control-panel/request-access",
		"/v1/control-panel/forgot-password",
		"/v1/players/account/signup",
		"/v1/players/account/forgot-password",
		"/v1/control-panel/login",
		"/v1/players/account/login",
	}
	for _, path := range forms {
		t.Run(path, func(t *testing.T) {
			client := jarClient(t)
			_, csrf := getTurnstileForm(t, client, srv.URL+path)
			resp := postForm(t, client, srv.URL+path, url.Values{
				"_csrf":               {csrf},
				"email":               {"new@example.com"},
				"password":            {"correct-horse-battery"},
				"tenant_name":         {"Turnstile Test"},
				"project_description": {"A game."},
			}, nil)
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			assert.Equal(t, []any{http.StatusForbidden, true},
				[]any{resp.StatusCode, strings.Contains(string(body), turnstile.FailedMessage)}, string(body))
		})
	}
	assert.Empty(t, rec.Snapshot())
}

// The widget sends the named action, and a token for it passes and reaches the
// password check (401 for an unknown account); a token for another action does
// not. The names are literals so a wrong constant fails the test.
func TestTurnstile_login_should_accept_only_the_action_its_widget_sends(t *testing.T) {
	c := startCluster(t)
	srv, _ := newTurnstileServer(t, c, turnstile.NewWithEndpoint("site-key", "secret", turnstileTestHost, fakeSiteverify(t)), nil)
	cases := []struct{ path, action string }{
		{"/v1/control-panel/login", "cp_login"},
		{"/v1/players/account/login", "player_login"},
	}
	for _, tc := range cases {
		path := tc.path
		t.Run(path, func(t *testing.T) {
			client := jarClient(t)
			body, csrf := getTurnstileForm(t, client, srv.URL+path)
			m := dataActionRe.FindStringSubmatch(body)
			require.Len(t, m, 2, "widget action not found")
			require.Equal(t, tc.action, m[1])
			post := func(token string) int {
				resp := postForm(t, client, srv.URL+path, url.Values{
					"_csrf": {csrf}, "email": {"nobody@example.com"}, "password": {"correct-horse-battery"},
					turnstile.ResponseField: {token},
				}, nil)
				resp.Body.Close()
				return resp.StatusCode
			}

			assert.Equal(t, []int{http.StatusForbidden, http.StatusUnauthorized}, []int{post("other_action"), post(m[1])})
		})
	}
}

// A refused post with the right password must not reach the account: no
// failure counted, no 2FA pending cookie. The passed post then shows the
// account would have set that cookie.
func TestTurnstile_refused_login_should_leave_the_account_untouched(t *testing.T) {
	c := startCluster(t)
	cipher, err := twofactor.NewCipher(strings.Repeat("ab", 32))
	require.NoError(t, err)
	srv, _ := newTurnstileServer(t, c, turnstile.NewWithEndpoint("site-key", "secret", turnstileTestHost, fakeSiteverify(t)), cipher)
	const password = "correct-horse-battery"
	ctx := context.Background()

	adminID := seedControlPanelUser(t, c, "admin@example.com", password, false)
	_, err = c.bootstrapPool.Exec(ctx, `INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc, confirmed_at)
		VALUES ($1, '\x00', now())`, adminID)
	require.NoError(t, err)
	seedVerifiedPlayerAccount(t, c, "player@example.com", password)
	_, err = c.bootstrapPool.Exec(ctx, `INSERT INTO player_account_totp (player_account_id, secret_enc, confirmed_at)
		SELECT id, '\x00', now() FROM player_accounts WHERE email = $1`, "player@example.com")
	require.NoError(t, err)

	cases := []struct{ path, email, action, cookie string }{
		{"/v1/control-panel/login", "admin@example.com", turnstile.ActionCPLogin, "ggscale_control_panel_2fa"},
		{"/v1/players/account/login", "player@example.com", turnstile.ActionPlayerLogin, "ggscale_account_2fa"},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			client := jarClient(t)
			_, csrf := getTurnstileForm(t, client, srv.URL+tc.path)
			post := func(token string) (int, bool) {
				resp := postForm(t, client, srv.URL+tc.path, url.Values{
					"_csrf": {csrf}, "email": {tc.email}, "password": {password},
					turnstile.ResponseField: {token},
				}, nil)
				resp.Body.Close()
				for _, ck := range resp.Cookies() {
					if ck.Name == tc.cookie && ck.Value != "" {
						return resp.StatusCode, true
					}
				}
				return resp.StatusCode, false
			}

			adminFailures := func() int {
				var n int
				require.NoError(t, c.bootstrapPool.QueryRow(ctx,
					`SELECT login_failures FROM control_panel_users WHERE id = $1`, adminID).Scan(&n))
				return n
			}

			before := adminFailures()
			refusedStatus, refusedCookie := post("")
			after := adminFailures()
			_, passedCookie := post(tc.action)

			assert.Equal(t, []any{http.StatusForbidden, false, before, true},
				[]any{refusedStatus, refusedCookie, after, passedCookie})
		})
	}
}
