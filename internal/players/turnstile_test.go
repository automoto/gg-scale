package players

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/automoto/gg-scale/internal/webutil"
)

func serveHumanCheckSite(on bool, req *http.Request) *httptest.ResponseRecorder {
	var v *turnstile.Verifier
	if on {
		v = turnstile.New("site-key", "secret", "app.example.test")
	}
	h := New(Deps{Config: Config{Mount: true}, VerifySigningKey: playerTestVerifySigningKey, Turnstile: v})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func postAccountForm(path string, form url.Values) *http.Request {
	form.Set(webutil.CSRFFormField, "tok")
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: webutil.CSRFCookieName, Value: "tok"})
	return req
}

func TestHumanCheck_should_refuse_a_form_post_without_a_token(t *testing.T) {
	for _, path := range []string{"/account/signup", "/account/forgot-password"} {
		t.Run(path, func(t *testing.T) {
			rec := serveHumanCheckSite(true, postAccountForm(path, url.Values{"email": {"new@example.com"}, "password": {"correct-horse-battery"}}))

			assert.Equal(t, []any{http.StatusForbidden, true},
				[]any{rec.Code, strings.Contains(rec.Body.String(), turnstile.FailedMessage)})
		})
	}
}

func TestHumanCheck_should_render_widget_and_open_csp_only_when_on(t *testing.T) {
	for _, path := range []string{"/account/signup", "/account/forgot-password"} {
		for _, on := range []bool{true, false} {
			rec := serveHumanCheckSite(on, httptest.NewRequest(http.MethodGet, path, nil))

			assert.Equalf(t, []bool{on, on},
				[]bool{strings.Contains(rec.Body.String(), `class="cf-turnstile"`),
					strings.Contains(rec.Header().Get("Content-Security-Policy"), turnstile.Origin)},
				"%s on=%v", path, on)
		}
	}
}

func TestHumanCheck_should_leave_the_login_page_csp_closed(t *testing.T) {
	rec := serveHumanCheckSite(true, httptest.NewRequest(http.MethodGet, "/account/login", nil))

	assert.NotContains(t, rec.Header().Get("Content-Security-Policy"), turnstile.Origin)
}
