package players

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/webutil"
)

func serveSignupSite(signupDisabled bool, req *http.Request) *httptest.ResponseRecorder {
	h := New(Deps{Config: Config{Mount: true, SignupDisabled: signupDisabled}, VerifySigningKey: playerTestVerifySigningKey})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAccountSignupPage_should_refuse_when_signup_disabled(t *testing.T) {
	rec := serveSignupSite(true, httptest.NewRequest(http.MethodGet, "/account/signup", nil))

	assert.Equal(t, []any{http.StatusForbidden, true},
		[]any{rec.Code, strings.Contains(rec.Body.String(), signupClosedMessage)})
}

func TestAccountSignupPage_should_send_html_content_type_with_the_refusal(t *testing.T) {
	rec := serveSignupSite(true, httptest.NewRequest(http.MethodGet, "/account/signup", nil))

	assert.Equal(t, "text/html; charset=utf-8", rec.Result().Header.Get("Content-Type"))
}

func TestAccountSignup_should_refuse_when_signup_disabled(t *testing.T) {
	form := url.Values{webutil.CSRFFormField: {"tok"}, "email": {"new@example.com"}, "password": {"correct-horse-battery"}}
	req := httptest.NewRequest(http.MethodPost, "/account/signup", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: webutil.CSRFCookieName, Value: "tok"})

	rec := serveSignupSite(true, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestAccountSignup_should_refuse_a_display_name_that_does_not_fit(t *testing.T) {
	for reason, name := range map[string]string{
		"too long":      strings.Repeat("a", 65),
		"not printable": "a\x00b",
	} {
		form := url.Values{webutil.CSRFFormField: {"tok"}, "email": {"new@example.com"}, "password": {"correct-horse-battery"}, "display_name": {name}}
		req := httptest.NewRequest(http.MethodPost, "/account/signup", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: webutil.CSRFCookieName, Value: "tok"})

		rec := serveSignupSite(false, req)

		assert.Equal(t, []any{http.StatusUnprocessableEntity, true},
			[]any{rec.Code, strings.Contains(rec.Body.String(), "1 to 64 printable characters")}, reason)
	}
}

func TestAccountLoginPage_should_link_to_signup_only_when_signup_open(t *testing.T) {
	cases := map[bool]bool{false: true, true: false}
	for disabled, wantLink := range cases {
		rec := serveSignupSite(disabled, httptest.NewRequest(http.MethodGet, "/account/login", nil))

		assert.Equalf(t, wantLink, strings.Contains(rec.Body.String(), "Create an account"), "signup disabled=%v", disabled)
	}
}
