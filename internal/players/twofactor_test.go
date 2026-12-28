package players

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/twofactor"
)

const testTwoFactorHexKey = "6368616e676520746869732070617373776f726420746f206120736563726574"

func newTwoFactorTestHandler(t *testing.T) *Handler {
	t.Helper()
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	return &Handler{twoFactor: cipher, now: time.Now}
}

func requestWithCookie(name, value string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, accountChallengePath, nil)
	r.AddCookie(&http.Cookie{Name: name, Value: value})
	return r
}

func TestAccountTwoFactorCookie_roundtrip(t *testing.T) {
	h := newTwoFactorTestHandler(t)
	accountID := uuid.New()
	rec := httptest.NewRecorder()
	h.setAccountTwoFactorCookie(rec, accountID, "player@example.com", 7)
	cookie := rec.Result().Cookies()[0]
	require.Equal(t, accountTwoFactorCookieName, cookie.Name)
	assert.True(t, cookie.HttpOnly)

	pending, ok := h.accountTwoFactorPending(requestWithCookie(cookie.Name, cookie.Value))

	require.True(t, ok)
	assert.Equal(t, accountPending{AccountID: accountID, Email: "player@example.com", SessionEpoch: 7}, pending)
}

func TestAccountTwoFactorCookie_rejects_tampered_value(t *testing.T) {
	h := newTwoFactorTestHandler(t)
	rec := httptest.NewRecorder()
	h.setAccountTwoFactorCookie(rec, uuid.New(), "player@example.com", 0)
	cookie := rec.Result().Cookies()[0]

	_, ok := h.accountTwoFactorPending(requestWithCookie(cookie.Name, "x"+cookie.Value[1:]))

	assert.False(t, ok)
}

func TestAccountTwoFactorCookie_rejects_expired(t *testing.T) {
	h := newTwoFactorTestHandler(t)
	rec := httptest.NewRecorder()
	h.setAccountTwoFactorCookie(rec, uuid.New(), "player@example.com", 0)
	cookie := rec.Result().Cookies()[0]
	h.now = func() time.Time { return time.Now().Add(twofactor.PendingTTL + time.Minute) }

	_, ok := h.accountTwoFactorPending(requestWithCookie(cookie.Name, cookie.Value))

	assert.False(t, ok)
}

func TestAccountTwoFactorCookie_rejects_non_uuid_subject(t *testing.T) {
	// A control panel pending payload (int64 subject) signed with the same key
	// must not open as a player pending grant.
	h := newTwoFactorTestHandler(t)
	value := twofactor.EncodePending(h.twoFactor.PendingKey(), twofactor.Pending{
		Subject:   "42",
		Email:     "op@example.com",
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})

	_, ok := h.accountTwoFactorPending(requestWithCookie(accountTwoFactorCookieName, value))

	assert.False(t, ok)
}

func TestAccountTwoFactorPage_setup_card(t *testing.T) {
	const setupAction = `action="/v1/players/account/2fa/setup"`
	tests := []struct {
		name        string
		vm          AccountTwoFactorView
		contains    string
		notContains string
	}{
		{
			name:     "should_ask_for_the_current_password",
			vm:       AccountTwoFactorView{Available: true, HasPassword: true},
			contains: `<input name="current_password" type="password" autocomplete="current-password" required>`,
		},
		{
			name:     "should_offer_setup_to_an_account_with_a_password",
			vm:       AccountTwoFactorView{Available: true, HasPassword: true},
			contains: setupAction,
		},
		{
			name: "should_show_the_password_error",
			vm: AccountTwoFactorView{Available: true, HasPassword: true,
				FieldErrors: map[string]string{"setup_password": "Current password is incorrect"}},
			contains: `<small class="field-error">Current password is incorrect</small>`,
		},
		{
			name:        "should_tell_an_account_with_no_password_to_set_one",
			vm:          AccountTwoFactorView{Available: true},
			contains:    "Set a password first: use the forgot-password page, then come back.",
			notContains: setupAction,
		},
		{
			name:     "should_link_an_account_with_no_password_to_the_forgot_password_page",
			vm:       AccountTwoFactorView{Available: true},
			contains: `<a href="/v1/players/account/forgot-password">`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sb strings.Builder
			require.NoError(t, AccountTwoFactorPage(tt.vm).Render(context.Background(), &sb))

			assert.Contains(t, sb.String(), tt.contains)
			if tt.notContains != "" {
				assert.NotContains(t, sb.String(), tt.notContains)
			}
		})
	}
}

func TestAccountTwoFactorSetupPage_should_ask_for_the_current_password_to_confirm(t *testing.T) {
	var sb strings.Builder
	require.NoError(t, AccountTwoFactorSetupPage(AccountTwoFactorSetupView{}).Render(context.Background(), &sb))

	form := between(t, sb.String(), `action="/v1/players/account/2fa/confirm"`, "</form>")

	assert.Contains(t, form, `<input name="current_password" type="password" autocomplete="current-password" required>`)
}

func TestPlayerSite_should_throttle_two_factor_setup_above_auth_ip_burst(t *testing.T) {
	for _, step := range []string{"setup", "confirm"} {
		t.Run(step, func(t *testing.T) {
			h := newRateLimitedPlayerSite()
			// With no session, the handler answers each request with a
			// redirect to the login page, before any database work.
			var rec *httptest.ResponseRecorder
			for range int(ratelimit.AuthIPBurst) + 1 {
				rec = httptest.NewRecorder()
				h.ServeHTTP(rec, postAccountForm("/account/2fa/"+step, url.Values{}))
			}

			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		})
	}
}

func TestAccountTwoFactorCookie_requires_cipher(t *testing.T) {
	h := newTwoFactorTestHandler(t)
	rec := httptest.NewRecorder()
	h.setAccountTwoFactorCookie(rec, uuid.New(), "player@example.com", 0)
	cookie := rec.Result().Cookies()[0]
	h.twoFactor = nil

	_, ok := h.accountTwoFactorPending(requestWithCookie(cookie.Name, cookie.Value))

	assert.False(t, ok)
}
