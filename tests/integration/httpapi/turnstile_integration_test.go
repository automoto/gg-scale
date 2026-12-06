//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/turnstile"
)

// A post without a token fails before any call to Cloudflare, so these run
// offline.
func TestTurnstile_should_refuse_every_checked_form_without_a_token(t *testing.T) {
	c := startCluster(t)
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE platform_signup_config SET public_tenant_signup_enabled = true`)
	require.NoError(t, err)
	srv, rec := newControlPanelAndPlayerServerWithDeps(t, c, controlpanel.Config{
		Mount: true, BaseURL: "http://app.example.test", MailFrom: "no-reply@example.test",
	}, ratelimit.NewCacheLimiter(c.cache), func(d *httpapi.Deps) {
		d.Turnstile = turnstile.New("site-key", "secret", "app.example.test")
	})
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
			resp, err := client.Get(srv.URL + path)
			require.NoError(t, err)
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			require.Contains(t, string(body), `class="cf-turnstile"`)
			require.Contains(t, resp.Header.Get("Content-Security-Policy"), turnstile.Origin)

			// The control panel forgot-password form has no CSRF field.
			var csrf string
			if m := csrfFieldRe.FindStringSubmatch(string(body)); len(m) == 2 {
				csrf = m[1]
			}
			resp = postForm(t, client, srv.URL+path, url.Values{
				"_csrf":               {csrf},
				"email":               {"new@example.com"},
				"password":            {"correct-horse-battery"},
				"tenant_name":         {"Turnstile Test"},
				"project_description": {"A game."},
			}, nil)
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()

			assert.Equal(t, []any{http.StatusForbidden, true},
				[]any{resp.StatusCode, strings.Contains(string(body), turnstile.FailedMessage)}, string(body))
		})
	}
	assert.Empty(t, rec.Snapshot())
}
