package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/tenant"
)

func TestValidPrintableName(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"simple", "Nova Fox", true},
		{"unicode", "Ñova★", true},
		{"max_length", strings.Repeat("x", 64), true},
		{"empty", "", false},
		{"too_long", strings.Repeat("x", 65), false},
		{"control_char", "bad\aname", false},
		{"newline", "line\nbreak", false},
		{"tab", "tab\there", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, validPrintableName(tc.in, displayNameMaxChars))
		})
	}
}

func TestProfilePatch_should_refuse_an_email_change_before_any_lookup_when_the_address_is_over_the_code_mail_limit(t *testing.T) {
	// Arrange: the Deps have no Pool, so a lookup panics.
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		registerProfileRoutes(groupAPI(r, newHumaConfig("test")),
			Deps{Limiter: denyLimiter{retryAfter: 30 * time.Second}, CodeMailIPMaxPerHour: 1})
	})
	req := httptest.NewRequest(http.MethodPatch, "/v1/profile", strings.NewReader(`{"email":"new@example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := tenant.WithAPIKey(req.Context(), tenant.APIKey{TenantID: 7, Type: tenant.KeyTypePublishable})
	req = req.WithContext(playerauth.WithID(ctx, 42))
	rec := httptest.NewRecorder()

	// Act
	require.NotPanics(t, func() { r.ServeHTTP(rec, req) }, "no lookup must run")

	// Assert
	assert.Equal(t, []any{http.StatusTooManyRequests, "30"}, []any{rec.Code, rec.Header().Get("Retry-After")})
}
