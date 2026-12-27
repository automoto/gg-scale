//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/realtime"
	"github.com/automoto/gg-scale/internal/tenant"
)

// newRealtimeServer builds a full router with the WS hub enabled and a fast
// heartbeat so lifecycle revalidation fires within the test's patience.
func newRealtimeServer(t *testing.T, c *cluster) *httptest.Server {
	t.Helper()
	return newRealtimeServerWithLimiter(t, c, ratelimit.NewCacheLimiter(c.cache))
}

// newRealtimeServerWithLimiter is newRealtimeServer with the given limiter.
func newRealtimeServerWithLimiter(t *testing.T, c *cluster, lim ratelimit.Limiter) *httptest.Server {
	t.Helper()
	return newRealtimeServerOn(t, c, db.NewPool(c.appPool), lim, 100*time.Millisecond)
}

func newRealtimeServerOn(t *testing.T, c *cluster, pool *db.Pool, lim ratelimit.Limiter, heartbeat time.Duration) *httptest.Server {
	t.Helper()
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)

	router := httpapi.NewRouter(httpapi.Deps{
		Version: "v1", Commit: "test",
		Pool:              pool,
		Lookup:            tenant.NewSQLLookup(c.appPool),
		Limiter:           lim,
		Signer:            signer,
		Cache:             c.cache,
		RBAC:              authorizer,
		Hub:               realtime.NewHub(),
		RealtimeHeartbeat: heartbeat,
	})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return srv
}

func dialRealtime(t *testing.T, ctx context.Context, srvURL, apiKey, sessionToken string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/v1/ws"
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Authorization":   {"Bearer " + apiKey},
		"X-Session-Token": {sessionToken},
	}})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	require.NoError(t, err)
	return conn
}

// expectSocketClose fails unless the connection's read loop ends within the
// deadline (the server closed the socket).
func expectSocketClose(t *testing.T, ctx context.Context, conn *websocket.Conn, msg string) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _, err := conn.Read(readCtx)
	require.Error(t, err, msg)
	require.NotErrorIs(t, err, context.DeadlineExceeded, msg)
}

func TestRealtime_open_socket_closes_when_tenant_disabled(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ws-dis")
	srv := newRealtimeServer(t, c)

	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ws-dis")
	conn := dialRealtime(t, ctx, srv.URL, "key-ws-dis", tok)
	defer conn.CloseNow() //nolint:errcheck // best-effort cleanup

	// Disable the tenant AFTER the handshake: the heartbeat revalidation
	// must terminate the established socket.
	_, err := c.bootstrapPool.Exec(ctx,
		`UPDATE tenants SET disabled_at = now(), disabled_by = 'platform' WHERE id = $1`, tenantID)
	require.NoError(t, err)

	expectSocketClose(t, ctx, conn, "an open socket must close after tenant disable")
}

func TestRealtime_open_socket_closes_when_session_epoch_bumps(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ws-epoch")
	srv := newRealtimeServer(t, c)

	tok, playerID := anonymousLoginWithID(t, srv.URL, "key-ws-epoch")
	conn := dialRealtime(t, ctx, srv.URL, "key-ws-epoch", tok)
	defer conn.CloseNow() //nolint:errcheck // best-effort cleanup

	// An epoch bump is what unlink / ban / disable / password change do.
	_, err := c.bootstrapPool.Exec(ctx,
		`UPDATE project_players SET session_epoch = session_epoch + 1 WHERE id = $1`, playerID)
	require.NoError(t, err)

	expectSocketClose(t, ctx, conn, "an open socket must close after a session-epoch bump")
}

// slowNetwork adds a delay to each round trip to the database.
type slowNetwork struct {
	on atomic.Bool
}

func (n *slowNetwork) wait() {
	if n.on.Load() {
		time.Sleep(20 * time.Millisecond)
	}
}

func (n *slowNetwork) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	n.wait()
	return ctx
}
func (n *slowNetwork) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (n *slowNetwork) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	n.wait()
	return ctx
}
func (n *slowNetwork) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (n *slowNetwork) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// The check of one connection takes about 0.1 s here, and a connection closes
// after 1 s without a check.
func TestRealtime_should_keep_healthy_sockets_when_many_tenants_are_connected(t *testing.T) {
	for name, tenants := range map[string]int{"few tenants": 2, "many tenants": 30} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			network := &slowNetwork{}
			cfg := c.appPool.Config()
			cfg.ConnConfig.Tracer = network
			slow, err := pgxpool.NewWithConfig(context.Background(), cfg)
			require.NoError(t, err)
			t.Cleanup(slow.Close)
			srv := newRealtimeServerOn(t, c, db.NewPool(slow), ratelimit.NewCacheLimiter(c.cache), 250*time.Millisecond)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var closed atomic.Int32
			for i := range tenants {
				key := fmt.Sprintf("many-%d", i)
				seedTenantWithAPIKey(t, c.bootstrapPool, 0, key)
				tok, _ := anonymousLoginWithID(t, srv.URL, key)
				conn := dialRealtime(t, ctx, srv.URL, key, tok)
				defer conn.CloseNow() //nolint:errcheck // best-effort cleanup
				go func() {
					if _, _, err := conn.Read(ctx); err != nil && ctx.Err() == nil {
						closed.Add(1)
					}
				}()
			}

			network.on.Store(true)
			time.Sleep(5 * time.Second)

			assert.Zero(t, closed.Load(), "healthy connections that the server closed")
		})
	}
}

func TestPresence_should_refuse_a_long_session_id(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newRealtimeServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	for size, want := range map[int]int{128: http.StatusOK, 129: http.StatusUnprocessableEntity} {
		resp, _ := authedReq(t, http.MethodPut, srv.URL+"/v1/presence", "k", tok,
			map[string]string{"status": "online", "session_id": strings.Repeat("x", size)})

		assert.Equal(t, want, resp.StatusCode, "length %d", size)
	}
}
