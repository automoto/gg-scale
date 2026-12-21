package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/verifycode"
)

// The two operations that take an email code. The request has no API key, so
// a handler that runs answers 400 "api key has no project pin". A 422 is from
// the schema: the handler did not run.
var emailCodeBodies = map[string]struct{ path, body string }{
	"verify":        {"/v1/auth/verify", `{"email":"p@example.com","code":%q,"password":"correct-horse-battery"}`},
	"reset confirm": {"/v1/auth/password-reset/confirm", `{"email":"p@example.com","code":%q,"new_password":"correct-horse-battery"}`},
}

func postEmailCode(path, body string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		api := groupAPI(r, newHumaConfig("test"))
		registerAuthPasswordRoutes(api, api, Deps{})
		registerAuthVerifyRoute(api, Deps{})
	})
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestEmailCode_should_be_refused_before_the_handler_when_it_is_not_8_digits(t *testing.T) {
	codes := map[string]string{
		"6 digits":          "123456",
		"7 digits":          "1234567",
		"9 digits":          "123456789",
		"letters":           "1234abcd",
		"spaces":            " 123456 ",
		"empty":             "",
		"full-width digits": "１２３４５６７８",
	}
	for route, tc := range emailCodeBodies {
		for name, code := range codes {
			t.Run(route+"/"+name, func(t *testing.T) {
				rec := postEmailCode(tc.path, fmt.Sprintf(tc.body, code))

				assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			})
		}
	}
}

func TestEmailCode_should_be_refused_before_the_handler_when_the_body_has_no_code(t *testing.T) {
	bodies := map[string]struct{ path, body string }{
		"verify":        {"/v1/auth/verify", `{"email":"p@example.com","password":"correct-horse-battery"}`},
		"reset confirm": {"/v1/auth/password-reset/confirm", `{"email":"p@example.com","new_password":"correct-horse-battery"}`},
	}
	for route, tc := range bodies {
		t.Run(route, func(t *testing.T) {
			rec := postEmailCode(tc.path, tc.body)

			assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		})
	}
}

func TestEmailCode_should_reach_the_handler_when_it_is_8_digits(t *testing.T) {
	generated, err := verifycode.GenerateCode()
	require.NoError(t, err)
	codes := map[string]string{"leading zeros": "00012345", "generated": generated}
	for route, tc := range emailCodeBodies {
		for name, code := range codes {
			t.Run(route+"/"+name, func(t *testing.T) {
				rec := postEmailCode(tc.path, fmt.Sprintf(tc.body, code))

				assert.Contains(t, rec.Body.String(), "api key has no project pin")
			})
		}
	}
}
