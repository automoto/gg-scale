package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
)

func newSignupRouter(d Deps) http.Handler {
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		api := groupAPI(r, newHumaConfig("test"))
		registerAuthPasswordRoutes(api, api, d)
	})
	return r
}

func postSignup(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/signup", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthSignup_should_return_403_when_player_signup_disabled(t *testing.T) {
	cases := map[string]string{
		"valid body":     `{"email":"new@example.com","password":"correct-horse-battery"}`,
		"malformed body": `{"email":`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			rec := postSignup(newSignupRouter(Deps{PlayerSignupDisabled: true}), body)

			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		})
	}
}

func TestAuthSignup_should_parse_the_body_when_player_signup_enabled(t *testing.T) {
	rec := postSignup(newSignupRouter(Deps{}), `{"email":`)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
}
