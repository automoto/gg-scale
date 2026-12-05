package players

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/sso"
	"github.com/automoto/gg-scale/internal/webutil"
)

func newSignupDisabledSite() http.Handler {
	return New(Deps{Config: Config{Mount: true, SignupDisabled: true}, VerifySigningKey: playerTestVerifySigningKey})
}

func TestAccountSignupPage_should_refuse_when_signup_disabled(t *testing.T) {
	rec := httptest.NewRecorder()

	newSignupDisabledSite().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/account/signup", nil))

	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestAccountSignup_should_refuse_when_signup_disabled(t *testing.T) {
	form := url.Values{webutil.CSRFFormField: {"tok"}, "email": {"new@example.com"}, "password": {"correct-horse-battery"}}
	req := httptest.NewRequest(http.MethodPost, "/account/signup", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: webutil.CSRFCookieName, Value: "tok"})
	rec := httptest.NewRecorder()

	newSignupDisabledSite().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestSSOSignUp_should_refuse_when_signup_disabled(t *testing.T) {
	h := newHandler(Deps{Config: Config{SignupDisabled: true}, VerifySigningKey: playerTestVerifySigningKey})
	rec := httptest.NewRecorder()
	id := sso.Identity{Provider: "google", Subject: "sub-1", Email: "new@example.com", EmailVerified: true}

	h.ssoSignUp(rec, httptest.NewRequest(http.MethodGet, "/account/sso/google/callback", nil), id)

	assert.Equal(t, http.StatusForbidden, rec.Code)
}
