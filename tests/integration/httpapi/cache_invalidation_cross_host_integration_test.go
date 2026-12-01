//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/cacheinvalidation"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/realtime"
	"github.com/automoto/gg-scale/internal/tenant"
)

func newInvalidationHost(t *testing.T, c *cluster) (*httptest.Server, *cacheinvalidation.Listener) {
	t.Helper()
	pool := db.NewPool(c.appPool)
	store := memory.New()
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	registry := prometheus.NewRegistry()
	keyCache := tenant.NewKeyCache(tenant.NewSQLLookup(c.appPool), time.Hour, 100)
	overrides := ratelimit.NewCachedOverrideStore(ratelimit.NewDBOverrideStore(pool), time.Hour)
	epochs := httpapi.NewSessionEpochCache(pool, time.Hour, registry)
	listener := cacheinvalidation.New(pool, keyCache, overrides, epochs, registry)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		listener.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	srv := httptest.NewServer(httpapi.NewRouter(httpapi.Deps{
		Version: "v1", Commit: "test", Pool: pool,
		Lookup: keyCache.Lookup, APIKeyCache: keyCache,
		Limiter: ratelimit.NewCacheLimiter(store), RateLimitOverrides: overrides,
		Signer: signer, SessionEpochValidator: epochs, Cache: store, Registry: registry,
		RBAC: authorizer, Hub: realtime.NewHub(), RealtimeHeartbeat: 100 * time.Millisecond,
	}))
	t.Cleanup(srv.Close)
	require.Eventually(t, listener.Healthy, 5*time.Second, 10*time.Millisecond)
	return srv, listener
}

// commitWithNotify runs an out-of-band write and its cache notification in one
// transaction, as the Go write paths do.
func commitWithNotify(t *testing.T, pool *pgxpool.Pool, notify func(context.Context, pgx.Tx) error, sql string, args ...any) {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, sql, args...)
	require.NoError(t, err)
	require.NoError(t, notify(ctx, tx))
	require.NoError(t, tx.Commit(ctx))
}

func TestCacheInvalidation_should_revoke_other_host_caches_within_one_second(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "cross-host-cache")
	east, _ := newInvalidationHost(t, c)
	west, _ := newInvalidationHost(t, c)
	token, _ := anonymousLoginWithID(t, east.URL, "cross-host-cache")

	resp, body := authedReq(t, http.MethodGet, west.URL+"/v1/profile", "cross-host-cache", token, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	ticket := realtimeTicket(t, west.URL, "cross-host-cache", token)
	// Self-disable on east bumps the epoch; only the notification tells west.
	resp, body = authedReq(t, http.MethodPost, east.URL+"/v1/auth/disable", "cross-host-cache", token, map[string]any{})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
	require.Eventually(t, func() bool {
		resp, _ := authedReq(t, http.MethodGet, west.URL+"/v1/profile", "cross-host-cache", token, nil)
		return resp.StatusCode == http.StatusUnauthorized
	}, time.Second, 10*time.Millisecond, "epoch revocation did not reach the other host")
	status := dialWithTicket(t, west.URL, ticket)
	require.Equal(t, http.StatusUnauthorized, status, "WebSocket ticket auth must use the invalidated epoch cache")

	// A fresh player keeps the API-key cache warm after the old token is revoked.
	freshToken, _ := anonymousLoginWithID(t, east.URL, "cross-host-cache")
	resp, body = authedReq(t, http.MethodGet, west.URL+"/v1/profile", "cross-host-cache", freshToken, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	commitWithNotify(t, c.bootstrapPool,
		func(ctx context.Context, tx pgx.Tx) error {
			return cacheinvalidation.NotifyOverrides(ctx, tx, tenantID)
		},
		`INSERT INTO rate_limit_overrides (tenant_id, kind, rate, burst) VALUES ($1, 'api', 0, 0)`, tenantID)
	require.Eventually(t, func() bool {
		resp, _ := authedReq(t, http.MethodGet, west.URL+"/v1/profile", "cross-host-cache", freshToken, nil)
		return resp.StatusCode == http.StatusTooManyRequests
	}, time.Second, 10*time.Millisecond, "override change did not reach the other host")

	commitWithNotify(t, c.bootstrapPool,
		func(ctx context.Context, tx pgx.Tx) error { return cacheinvalidation.NotifyAPIKeys(ctx, tx, tenantID) },
		`UPDATE api_keys SET revoked_at = now() WHERE tenant_id = $1`, tenantID)
	for name, host := range map[string]*httptest.Server{"east": east, "west": west} {
		require.Eventually(t, func() bool {
			resp, _ := authedReq(t, http.MethodGet, host.URL+"/v1/profile", "cross-host-cache", freshToken, nil)
			return resp.StatusCode == http.StatusForbidden
		}, time.Second, 10*time.Millisecond, "API-key revocation did not reach %s", name)
	}
}

// firstInvalidation listens on the cache-invalidation channel, runs act, and
// returns the first payload delivered after it.
func firstInvalidation(t *testing.T, pool *pgxpool.Pool, act func()) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{})
	payloads := make(chan string, 8)
	listenDone := make(chan error, 1)
	go func() {
		listenDone <- db.NewPool(pool).ListenChannelReady(ctx, cacheinvalidation.Channel,
			func() { close(ready) }, func(payload string) { payloads <- payload })
	}()
	defer func() {
		cancel()
		<-listenDone
	}()
	<-ready
	act()
	select {
	case payload := <-payloads:
		return payload
	case <-time.After(time.Second):
		t.Fatal("no cache invalidation within one second")
		return ""
	}
}

func TestCacheInvalidation_should_notify_epoch_bump_but_not_player_create(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "player-create-notify")
	srv, _ := newInvalidationHost(t, c)
	var playerID int64

	// Player create bumps tenants.player_count and must send nothing; the
	// disable that follows must be the first notification on the channel.
	first := firstInvalidation(t, c.bootstrapPool, func() {
		var token string
		token, playerID = anonymousLoginWithID(t, srv.URL, "player-create-notify")
		resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/disable", "player-create-notify", token, map[string]any{})
		require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
	})

	assert.JSONEq(t, fmt.Sprintf(`{"kind":"session_epoch","player_id":%d}`, playerID), first)
}

func TestCacheInvalidation_should_notify_each_player_epoch_on_tenant_ban(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "cp-ban-notify")
	adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	var playerID int64
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`INSERT INTO project_players (tenant_id, project_id, external_id) VALUES ($1, $2, 'banned') RETURNING id`,
		tenantID, projectID).Scan(&playerID))
	linkPlayerAccount(t, c, playerID)
	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")
	base := srv.URL + "/v1/control-panel" + playerDeleteBase(tenantID, projectID, playerID)

	first := firstInvalidation(t, c.bootstrapPool, func() {
		resp := postForm(t, noRedirectClient(), base+"/ban", url.Values{"_csrf": {csrf}, "ban": {"true"}}, cookie)
		resp.Body.Close()
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	})

	assert.JSONEq(t, fmt.Sprintf(`{"kind":"session_epoch","player_id":%d}`, playerID), first)
}

func TestCacheInvalidation_should_notify_api_key_when_a_platform_admin_changes_a_tenant(t *testing.T) {
	tests := []struct {
		name string
		seed string
		path string
		form url.Values
	}{
		{"tier change", ``, "/settings/tier", url.Values{"tier": {"1"}}},
		{"disable", ``, "/settings/disable", url.Values{}},
		{"enable", `UPDATE tenants SET disabled_at = now(), disabled_by = 'platform' WHERE id = $1`, "/settings/enable", url.Values{}},
		{"connection limit set", ``, "/rate-limits/connections", url.Values{"sustained": {"250000"}, "ceiling": {"500000"}}},
		{"connection limit clear",
			`INSERT INTO connection_limit_overrides (tenant_id, sustained, ceiling) VALUES ($1, 250000, 500000)`,
			"/rate-limits/connections", url.Values{"sustained": {""}, "ceiling": {""}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := startCluster(t)
			tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "cp-tenant-notify")
			seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", true)
			if tc.seed != "" {
				_, err := c.bootstrapPool.Exec(t.Context(), tc.seed, tenantID)
				require.NoError(t, err)
			}
			srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())
			cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")
			tc.form.Set("_csrf", csrf)
			target := fmt.Sprintf("%s/v1/control-panel/tenants/%d%s", srv.URL, tenantID, tc.path)

			first := firstInvalidation(t, c.bootstrapPool, func() {
				resp := postForm(t, noRedirectClient(), target, tc.form, cookie)
				resp.Body.Close()
				require.Equal(t, http.StatusSeeOther, resp.StatusCode)
			})

			assert.JSONEq(t, fmt.Sprintf(`{"kind":"api_key","tenant_id":%d}`, tenantID), first)
		})
	}
}
