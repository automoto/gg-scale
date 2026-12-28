package players

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/webassets"
	"github.com/automoto/gg-scale/internal/webutil"
)

var playerTestVerifySigningKey = []byte("0123456789abcdef0123456789abcdef")

func TestAccountVerifyCookieSurvivesHandlerReconstruction(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	first := newHandler(Deps{VerifySigningKey: key})
	second := newHandler(Deps{VerifySigningKey: key})
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	first.now = func() time.Time { return now }
	second.now = func() time.Time { return now }
	accountID := uuid.New()
	recorder := httptest.NewRecorder()

	first.setAccountVerifyCookie(recorder, accountID, "player@example.com", 0)
	request := httptest.NewRequest(http.MethodGet, "/account/verify", nil)
	request.AddCookie(recorder.Result().Cookies()[0])
	got, ok := second.accountVerifyCookie(request)

	require.True(t, ok)
	assert.Equal(t, accountID, got.AccountID)
}

func TestValidEmail(t *testing.T) {
	tests := []struct {
		email string
		ok    bool
	}{
		{"a@b.c", true},
		{"user@example.com", true},
		{"", false},
		{"noat", false},
		{"@nodomain.com", false},
		{"user@", false},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.ok, validEmail(tc.email), "email=%q", tc.email)
	}
}

func TestEncodeDecodeVerifyCookie_roundtrip(t *testing.T) {
	key := []byte("test-signing-key-32-bytes-long-aa")
	p := verifyCookiePayload{PlayerID: 99, ProjectID: 7, Email: "p@example.com"}
	enc := encodeVerifyCookie(p, key)
	require.NotEmpty(t, enc)
	out, ok := decodeVerifyCookie(enc, key)
	require.True(t, ok)
	assert.Equal(t, p, out)
}

func TestDecodeVerifyCookie_rejects_tampered_payload(t *testing.T) {
	key := []byte("k")
	enc := encodeVerifyCookie(verifyCookiePayload{PlayerID: 1, ProjectID: 1, Email: "a@b.c"}, key)
	bad := "x" + enc[1:]
	_, ok := decodeVerifyCookie(bad, key)
	assert.False(t, ok)
}

func TestDecodeVerifyCookie_rejects_wrong_key(t *testing.T) {
	enc := encodeVerifyCookie(verifyCookiePayload{PlayerID: 1, ProjectID: 1, Email: "a@b.c"}, []byte("kA"))
	_, ok := decodeVerifyCookie(enc, []byte("kB"))
	assert.False(t, ok)
}

func TestDecodeVerifyCookie_rejects_garbage(t *testing.T) {
	for _, raw := range []string{"", "no-dot", "..", "ZZ?"} {
		_, ok := decodeVerifyCookie(raw, []byte("k"))
		assert.False(t, ok, "raw=%q", raw)
	}
}

func TestPlayerPagesAllowFirstPartyStylesButNoScripts(t *testing.T) {
	h := New(Deps{Config: Config{Mount: true}, VerifySigningKey: playerTestVerifySigningKey})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/account/login", nil)

	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	csp := rec.Header().Get("Content-Security-Policy")
	assert.Contains(t, csp, "default-src 'none'")
	assert.Contains(t, csp, "style-src 'self'")
	assert.Contains(t, csp, "font-src 'self'")
	assert.Contains(t, csp, "img-src 'self' data:")
	assert.Contains(t, csp, "script-src 'none'")
	assert.NotContains(t, csp, "unsafe-inline")
}

func TestPlayerPagesLinkSharedStylesheetsAndRunNoScript(t *testing.T) {
	h := New(Deps{Config: Config{Mount: true}, VerifySigningKey: playerTestVerifySigningKey})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/account/login", nil)

	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	html := rec.Body.String()
	assert.Contains(t, html, `data-theme="dark"`)
	// Stylesheet links carry the cache-busting content version.
	assert.Contains(t, html, `href="`+webassets.URL("pico.min.css")+`"`)
	assert.Contains(t, html, `href="`+webassets.URL("app.css")+`"`)
	// Player pages remain script-free.
	assert.NotContains(t, html, "<script")
	assert.NotContains(t, html, "<style")
}

func newRateLimitedPlayerSite() http.Handler {
	return New(Deps{
		Config:           Config{Mount: true},
		VerifySigningKey: playerTestVerifySigningKey,
		Limiter:          ratelimit.NewCacheLimiter(memory.New()),
		Registry:         prometheus.NewRegistry(),
	})
}

func TestPlayerSite_should_not_throttle_page_gets_above_auth_ip_burst(t *testing.T) {
	h := newRateLimitedPlayerSite()
	pages := []string{"/account/", "/account/friends", "/account/2fa", "/account/remote-addrs", "/account/login", "/account/signup"}

	statuses := map[int]int{}
	for range int(ratelimit.AuthIPBurst) + 1 {
		for _, page := range pages {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, page, nil))
			statuses[rec.Code]++
		}
	}

	assert.Zero(t, statuses[http.StatusTooManyRequests])
}

// signupBurst sends one more invalid signup than the auth bucket holds, all
// from one IP, and returns the last response. Each invalid signup stops at
// form validation, before any database work.
func signupBurst(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	h := newRateLimitedPlayerSite()
	form := url.Values{webutil.CSRFFormField: {"tok"}, "email": {"not-an-email"}}
	var rec *httptest.ResponseRecorder
	for i := range int(ratelimit.AuthIPBurst) + 1 {
		req := httptest.NewRequest(http.MethodPost, "/account/signup", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: webutil.CSRFCookieName, Value: "tok"})
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if i < int(ratelimit.AuthIPBurst) {
			require.Equalf(t, http.StatusUnprocessableEntity, rec.Code, "request %d", i+1)
		}
	}
	return rec
}

func TestPlayerSite_should_throttle_credential_post_above_auth_ip_burst(t *testing.T) {
	rec := signupBurst(t)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
}

func TestPlayerSite_should_set_retry_after_on_throttled_credential_post(t *testing.T) {
	rec := signupBurst(t)

	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
}

// ssoChangePaths are the routes that link and unlink a sign-in provider. Both
// compare the account password.
var ssoChangePaths = map[string]string{
	"link":   "/account/sso/google/link",
	"unlink": "/account/sso/google/unlink",
}

// csrfPost sends a signed-out POST with a CSRF cookie and a form field that
// agree.
func csrfPost(h http.Handler, path string) *httptest.ResponseRecorder {
	form := url.Values{webutil.CSRFFormField: {"tok"}}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: webutil.CSRFCookieName, Value: "tok"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// A signed-out link or unlink stops at the session check, before any database
// work, but it spends from the auth bucket first.
func TestPlayerSite_should_throttle_sso_link_and_unlink_above_auth_ip_burst(t *testing.T) {
	for name, path := range ssoChangePaths {
		t.Run(name, func(t *testing.T) {
			h := newRateLimitedPlayerSite()
			for range int(ratelimit.AuthIPBurst) {
				csrfPost(h, path)
			}

			rec := csrfPost(h, path)

			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		})
	}
}

func TestPlayerSite_should_refuse_sso_link_and_unlink_without_a_csrf_cookie(t *testing.T) {
	for name, path := range ssoChangePaths {
		t.Run(name, func(t *testing.T) {
			h := newRateLimitedPlayerSite()
			rec := httptest.NewRecorder()

			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))

			assert.Equal(t, "missing csrf cookie\n", rec.Body.String())
		})
	}
}

// TestPlayerSite_should_refuse_a_cross_site_write_on_every_route walks every
// state-changing route, so a new route cannot miss the cross-origin check.
func TestPlayerSite_should_refuse_a_cross_site_write_on_every_route(t *testing.T) {
	h := New(Deps{Config: Config{Mount: true}, VerifySigningKey: playerTestVerifySigningKey})
	routes, ok := h.(chi.Routes)
	require.True(t, ok)
	param := regexp.MustCompile(`\{[^}]+\}`)

	refused := map[string]bool{}
	want := map[string]bool{}
	require.NoError(t, chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
			return nil
		}
		req := httptest.NewRequest(method, param.ReplaceAllString(route, "1"), nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example")
		refused[route] = refusedAsCrossOrigin(h, req)
		want[route] = true
		return nil
	}))

	require.NotEmpty(t, refused)
	assert.Equal(t, want, refused)
}

// refusedAsCrossOrigin reports whether the cross-origin check answered the
// request. A handler that panics (it ran with no database) did not.
func refusedAsCrossOrigin(h http.Handler, req *http.Request) (refused bool) {
	defer func() {
		if recover() != nil {
			refused = false
		}
	}()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), "cross-origin request detected")
}

func TestPlayerSite_should_trust_a_post_from_the_base_url_origin(t *testing.T) {
	h := New(Deps{Config: Config{Mount: true, BaseURL: "https://play.example"}, VerifySigningKey: playerTestVerifySigningKey})
	req := httptest.NewRequest(http.MethodPost, "http://ggscale:8080/account/signup", nil)
	req.Header.Set("Origin", "https://play.example")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// The request passed the origin check and reached the CSRF check.
	assert.Equal(t, "missing csrf cookie\n", rec.Body.String())
}

func TestPlayerLayouts_should_mark_html_with_product_attribute(t *testing.T) {
	const want = `<html lang="en" data-theme="dark" data-product="player">`
	layouts := map[string]templ.Component{
		"playerLayout":     playerLayout("t", playerNavFriends, "csrf", "a@example.com"),
		"playerAuthLayout": playerAuthLayout("t"),
	}

	for name, c := range layouts {
		var sb strings.Builder
		require.NoError(t, c.Render(context.Background(), &sb), name)

		assert.Contains(t, sb.String(), want, name)
	}
}

func renderPlayerLayout(t *testing.T, active playerNavDestination, email string) string {
	t.Helper()
	var sb strings.Builder
	require.NoError(t, playerLayout("t", active, "tok", email).Render(context.Background(), &sb))
	return sb.String()
}

// between returns the text after the first start marker, up to the next end marker.
func between(t *testing.T, html, start, end string) string {
	t.Helper()
	_, rest, ok := strings.Cut(html, start)
	require.True(t, ok, "missing %s", start)
	block, _, ok := strings.Cut(rest, end)
	require.True(t, ok, "missing %s after %s", end, start)
	return block
}

func hrefSet(block string) map[string]bool {
	hrefs := map[string]bool{}
	for _, m := range regexp.MustCompile(`href="([^"]+)"`).FindAllStringSubmatch(block, -1) {
		hrefs[m[1]] = true
	}
	return hrefs
}

func TestPlayerLayout_should_render_player_sidebar_and_drawer_with_same_links(t *testing.T) {
	want := map[string]bool{
		"/v1/players/account/":        true,
		"/v1/players/account/friends": true,
		"/v1/players/account/2fa":     true,
	}

	html := renderPlayerLayout(t, playerNavAccount, "p@example.com")

	sidebar := hrefSet(between(t, html, `<nav class="sidebar"`, `</nav>`))
	drawer := hrefSet(between(t, html, `<details class="nav-drawer">`, `</details>`))
	assert.Equal(t, []map[string]bool{want, want}, []map[string]bool{sidebar, drawer})
}

func TestPlayerLayout_should_mark_active_player_link(t *testing.T) {
	cases := map[playerNavDestination]string{
		playerNavAccount:  "Account",
		playerNavFriends:  "Friends",
		playerNavSecurity: "Security",
	}
	current := regexp.MustCompile(`aria-current="page">([^<]*)</a>`)

	for active, label := range cases {
		html := renderPlayerLayout(t, active, "p@example.com")

		var got []string
		for _, m := range current.FindAllStringSubmatch(html, -1) {
			got = append(got, m[1])
		}
		assert.Equal(t, []string{label, label}, got, string(active))
	}
}

func TestPlayerLayout_should_show_player_email_as_text_and_sign_out_form(t *testing.T) {
	html := renderPlayerLayout(t, playerNavFriends, "p@example.com")

	block := between(t, between(t, html, `<nav class="sidebar"`, `</nav>`), `<div class="nav-account">`, `</form>`)
	assert.Equal(t, []bool{true, false, true, true}, []bool{
		strings.Contains(block, "p@example.com"),
		strings.Contains(block, "<a "),
		strings.Contains(block, `<form method="post" action="/v1/players/account/logout">`),
		strings.Contains(block, `name="_csrf" value="tok"`),
	})
}

func TestPlayerLayout_should_put_full_email_in_title(t *testing.T) {
	html := renderPlayerLayout(t, playerNavFriends, "p@example.com")

	block := between(t, between(t, html, `<nav class="sidebar"`, `</nav>`), `<div class="nav-account">`, `</form>`)
	assert.Contains(t, block, `<p class="nav-email" title="p@example.com">`)
}

func TestPlayerLayout_should_omit_email_line_when_email_is_empty(t *testing.T) {
	html := renderPlayerLayout(t, playerNavAccount, "")

	block := between(t, between(t, html, `<nav class="sidebar"`, `</nav>`), `<div class="nav-account">`, `</form>`)
	assert.NotContains(t, block, "<p")
}

func TestPlayerLayout_should_link_logo_to_account_home(t *testing.T) {
	html := renderPlayerLayout(t, playerNavFriends, "p@example.com")

	assert.Equal(t, 2, strings.Count(html, `<a class="brand" href="/v1/players/account/"><img src="`+webassets.URL("logo-player.svg")+`" alt="GG Scale" class="brand-logo"></a>`))
}

func TestPlayerLayout_should_not_render_old_top_bar(t *testing.T) {
	html := renderPlayerLayout(t, playerNavAccount, "p@example.com")

	assert.NotContains(t, html, "app-header")
}

// Screen readers announce a list and its item count; bare links give neither.
func TestPlayerSidebar_should_put_the_nav_links_in_a_list(t *testing.T) {
	html := renderPlayerLayout(t, playerNavFriends, "a@example.com")

	assert.Contains(t, html, `<ul class="nav-list"><li><a href="/v1/players/account/">Account</a></li>`)
}
