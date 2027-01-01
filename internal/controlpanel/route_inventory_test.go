package controlpanel_test

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// guardTier classifies the authorization a mutating route must sit behind.
type guardTier string

const (
	// tierPublic: pre-session, gated by a secret/limiter (login, setup, verify,
	// magic-link acceptance).
	tierPublic guardTier = "public"
	// tierSession: any authenticated user, acting only on their own account.
	tierSession guardTier = "session"
	// tierTenantAdmin: requireTenantAccess(roleAdmin); finer owner-only or
	// platform-admin-only actions add an in-handler check on top.
	tierTenantAdmin guardTier = "tenant-admin"
	// tierPlatformAdmin: requirePlatformAdmin.
	tierPlatformAdmin guardTier = "platform-admin"
)

// postRouteGuards pins every mutating (POST) control-panel route to its
// intended authorization tier. chi.Walk cannot see middleware, so this is a
// tripwire, not a proof: adding, removing, or renaming a POST route fails this
// test until it is classified here — the forcing function to decide a new
// route's authorization and add a negative-authz test for it. A route that
// merely *moves* to a weaker middleware group keeps its pattern and is caught
// instead by the behavioural tests (e.g. TestControlPanelCreateTenant_non_platform_admin_denied).
var postRouteGuards = map[string]guardTier{
	"/setup/token":           tierPublic,
	"/setup":                 tierPublic,
	"/login":                 tierPublic,
	"/login/2fa":             tierPublic,
	"/forgot-password":       tierPublic,
	"/reset-password":        tierPublic,
	"/verify":                tierPublic,
	"/verify/resend":         tierPublic,
	"/request-access":        tierPublic,
	"/request-access/accept": tierPublic,
	"/invite/accept":         tierPublic,

	"/login/sso/{provider}/start":                 tierPublic,
	"/invite/accept/sso/{provider}/start":         tierPublic,
	"/request-access/accept/sso/{provider}/start": tierPublic,

	"/account/password":         tierSession,
	"/account/2fa/setup":        tierSession,
	"/account/2fa/confirm":      tierSession,
	"/account/2fa/disable":      tierSession,
	"/account/2fa/backup-codes": tierSession,

	"/account/sso/{provider}/link":   tierSession,
	"/account/sso/{provider}/unlink": tierSession,
	"/logout":                        tierSession,

	"/tenants":                                                           tierPlatformAdmin,
	"/admin/team/invite":                                                 tierPlatformAdmin,
	"/admin/team/invites/{inviteID}/revoke":                              tierPlatformAdmin,
	"/admin/tenant-signups/config":                                       tierPlatformAdmin,
	"/admin/tenant-signups/{id}/approve":                                 tierPlatformAdmin,
	"/admin/tenant-signups/{id}/deny":                                    tierPlatformAdmin,
	"/admin/change-requests/{id}/approve":                                tierPlatformAdmin,
	"/admin/fleet-release/tenants/{tenantID}/allocations/{allocationID}": tierPlatformAdmin,
	"/admin/change-requests/{id}/deny":                                   tierPlatformAdmin,
	"/admin/users/{userID}/disable":                                      tierPlatformAdmin,
	"/admin/users/{userID}/enable":                                       tierPlatformAdmin,
	"/admin/player-accounts/{accountID}/disable":                         tierPlatformAdmin,
	"/admin/player-accounts/{accountID}/enable":                          tierPlatformAdmin,

	"/tenants/{tenantID}/api-keys":                                              tierTenantAdmin,
	"/tenants/{tenantID}/api-keys/{apiKeyID}/label":                             tierTenantAdmin,
	"/tenants/{tenantID}/api-keys/{apiKeyID}/features":                          tierTenantAdmin,
	"/tenants/{tenantID}/api-keys/{apiKeyID}/revoke":                            tierTenantAdmin,
	"/tenants/{tenantID}/projects":                                              tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/allocations":                      tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/allocations/{allocID}/deallocate": tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets":                           tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets/{fleetID}":                 tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets/{fleetID}/delete":          tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets/{fleetID}/restore":         tierTenantAdmin,
	// Each write also checks (fleet_connection, manage) and both grants.
	"/tenants/{tenantID}/projects/{projectID}/fleets/connections":                            tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets/connections/{connectionID}":             tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets/connections/{connectionID}/test":        tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets/connections/test":                       tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets/connections/{connectionID}/test-values": tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/fleets/connections/{connectionID}/delete":      tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/leaderboards":                                  tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/leaderboards/{leaderboardID}":                  tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/leaderboards/{leaderboardID}/delete":           tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/leaderboards/{leaderboardID}/restore":          tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/leaderboards/{leaderboardID}/rollback":         tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/config":                                        tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/config/rollback":                               tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/allowed-origins":                               tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/management-tokens":                             tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/management-tokens/{tokenID}/revoke":            tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/steam-auth":                                    tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/players/bans/lift":                             tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/players/invite":                                tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/players/{playerID}/ban":                        tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/players/{playerID}/cancel-delete":              tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/players/{playerID}/disable":                    tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/players/{playerID}/link":                       tierTenantAdmin,
	"/tenants/{tenantID}/projects/{projectID}/players/{playerID}/request-delete":             tierTenantAdmin,
	"/tenants/{tenantID}/rate-limits/api":                                                    tierTenantAdmin,
	"/tenants/{tenantID}/rate-limits/connections":                                            tierTenantAdmin,
	"/tenants/{tenantID}/rate-limits/invites/recipient":                                      tierTenantAdmin,
	"/tenants/{tenantID}/rate-limits/projects/{projectID}/invites":                           tierTenantAdmin,
	"/tenants/{tenantID}/rate-limits/storage":                                                tierTenantAdmin,
	"/tenants/{tenantID}/rate-limits/projects/{projectID}/storage":                           tierTenantAdmin,
	"/tenants/{tenantID}/rate-limits/quotas":                                                 tierTenantAdmin,
	"/tenants/{tenantID}/settings/tier":                                                      tierTenantAdmin,
	"/tenants/{tenantID}/settings/custom-token":                                              tierTenantAdmin,
	"/tenants/{tenantID}/settings/features":                                                  tierTenantAdmin,
	"/tenants/{tenantID}/settings/change-requests":                                           tierTenantAdmin,
	"/tenants/{tenantID}/settings/disable":                                                   tierTenantAdmin,
	"/tenants/{tenantID}/settings/enable":                                                    tierTenantAdmin,
	"/tenants/{tenantID}/team/invite":                                                        tierTenantAdmin,
	"/tenants/{tenantID}/team/invites/{inviteID}/revoke":                                     tierTenantAdmin,
	"/tenants/{tenantID}/team/members/{userID}/roles":                                        tierTenantAdmin,
	"/tenants/{tenantID}/team/members/{membershipID}/remove":                                 tierTenantAdmin,
}

func TestControlPanelPostRoutesAreClassified(t *testing.T) {
	h := controlpanel.New(controlpanel.Deps{VerifySigningKey: make([]byte, verifycode.SigningKeySize), CSRFKey: make([]byte, controlpanel.CSRFKeySize)})
	routes, ok := h.(chi.Routes)
	require.True(t, ok)

	seen := map[string]bool{}
	require.NoError(t, chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method != http.MethodPost {
			return nil
		}
		seen[route] = true
		assert.Containsf(t, postRouteGuards, route,
			"new POST route %q is unclassified — add it to postRouteGuards with its guard tier and a negative-authz test", route)
		return nil
	}))
	for route := range postRouteGuards {
		assert.Truef(t, seen[route], "classified route %q no longer registered — remove it from postRouteGuards", route)
	}
}

func newRateLimitedControlPanel() http.Handler {
	return controlpanel.New(controlpanel.Deps{
		VerifySigningKey: make([]byte, verifycode.SigningKeySize), CSRFKey: make([]byte, controlpanel.CSRFKeySize),
		Limiter:  ratelimit.NewCacheLimiter(memory.New()),
		Registry: prometheus.NewRegistry(),
	})
}

func TestControlPanel_should_not_throttle_page_gets_above_auth_ip_burst(t *testing.T) {
	h := newRateLimitedControlPanel()
	pages := []string{"/login", "/login/2fa", "/setup", "/forgot-password", "/reset-password", "/verify"}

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

func TestControlPanel_should_throttle_credential_post_above_auth_ip_burst(t *testing.T) {
	h := newRateLimitedControlPanel()
	// With setup disabled, POST /setup/token answers 410 before any work.
	for i := range int(ratelimit.AuthIPBurst) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/setup/token", nil))
		require.Equalf(t, http.StatusGone, rec.Code, "request %d", i+1)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/setup/token", nil))

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
}

func TestControlPanel_should_rate_limit_signed_in_credential_checks(t *testing.T) {
	limited := map[string]bool{
		"/account/password":         true,
		"/account/2fa/setup":        true,
		"/account/2fa/confirm":      true,
		"/account/2fa/disable":      true,
		"/account/2fa/backup-codes": true,
		// Link and unlink compare the account password.
		"/account/sso/{provider}/link":   true,
		"/account/sso/{provider}/unlink": true,
	}
	// The session routes need a database to sign in, so compare middleware
	// counts: the limited routes carry exactly one more than /logout.
	middlewares := map[string]int{}
	routes, ok := newRateLimitedControlPanel().(chi.Routes)
	require.True(t, ok)
	require.NoError(t, chi.Walk(routes, func(method, route string, _ http.Handler, mws ...func(http.Handler) http.Handler) error {
		if method == http.MethodPost {
			middlewares[route] = len(mws)
		}
		return nil
	}))

	base := middlewares["/logout"]
	require.NotZero(t, base)
	for route := range limited {
		assert.Equalf(t, base+1, middlewares[route], "route %q", route)
	}
}

// TestControlPanel_should_refuse_a_cross_site_write_on_every_route walks every
// state-changing route, so a new route cannot miss the cross-origin check.
func TestControlPanel_should_refuse_a_cross_site_write_on_every_route(t *testing.T) {
	h := controlpanel.New(controlpanel.Deps{VerifySigningKey: make([]byte, verifycode.SigningKeySize), CSRFKey: make([]byte, controlpanel.CSRFKeySize)})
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

func TestControlPanel_should_trust_a_post_from_the_base_url_origin(t *testing.T) {
	h := controlpanel.New(controlpanel.Deps{
		VerifySigningKey: make([]byte, verifycode.SigningKeySize), CSRFKey: make([]byte, controlpanel.CSRFKeySize),
		Config: controlpanel.Config{BaseURL: "https://panel.example"},
	})
	req := httptest.NewRequest(http.MethodPost, "http://ggscale:8080/setup/token", nil)
	req.Header.Set("Origin", "https://panel.example")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	// With setup disabled, POST /setup/token answers 410 before any work.
	assert.Equal(t, http.StatusGone, rec.Code)
}
