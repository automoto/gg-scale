//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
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
		Pool:                 pool,
		Lookup:               tenant.NewSQLLookup(c.appPool),
		Limiter:              lim,
		Signer:               signer,
		Cache:                c.cache,
		RBAC:                 authorizer,
		ReadPool:             pool,
		Hub:                  realtime.NewHub(),
		RealtimeHeartbeat:    heartbeat,
		PresenceOfflineAfter: testOfflineAfter,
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

// signIn makes an anonymous player and returns its access and refresh token.
func signIn(t *testing.T, srvURL, apiKey string) (access, refresh string) {
	t.Helper()
	resp, body := authedReq(t, http.MethodPost, srvURL+"/v1/auth/anonymous", apiKey, "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	return tokens(t, body)
}

func tokens(t *testing.T, body []byte) (access, refresh string) {
	t.Helper()
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	require.NotEmpty(t, out.RefreshToken)
	return out.AccessToken, out.RefreshToken
}

func postToken(t *testing.T, url, apiKey, refresh string, want int) []byte {
	t.Helper()
	resp, body := authedReq(t, http.MethodPost, url, apiKey, "", map[string]string{"refresh_token": refresh})
	require.Equal(t, want, resp.StatusCode, string(body))
	return body
}

// closeCode reads until the server closes the socket. It returns 0 when the
// socket is still open after wait.
func closeCode(t *testing.T, conn *websocket.Conn, wait time.Duration) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	_, _, err := conn.Read(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return 0
	}
	return websocket.CloseStatus(err)
}

func TestRealtime_open_socket_after_a_logout(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(t *testing.T, srvURL, refresh string)
		want websocket.StatusCode
	}{
		"should close when the player signs out": {func(t *testing.T, srvURL, refresh string) {
			postToken(t, srvURL+"/v1/auth/logout", "k", refresh, http.StatusNoContent)
		}, websocket.StatusPolicyViolation},
		"should close when the player signs out after a refresh": {func(t *testing.T, srvURL, refresh string) {
			_, refresh = tokens(t, postToken(t, srvURL+"/v1/auth/refresh", "k", refresh, http.StatusOK))
			postToken(t, srvURL+"/v1/auth/logout", "k", refresh, http.StatusNoContent)
		}, websocket.StatusPolicyViolation},
		"should stay open after a refresh": {func(t *testing.T, srvURL, refresh string) {
			postToken(t, srvURL+"/v1/auth/refresh", "k", refresh, http.StatusOK)
		}, 0},
		"should stay open when another player signs out": {func(t *testing.T, srvURL, _ string) {
			_, other := signIn(t, srvURL, "k")
			postToken(t, srvURL+"/v1/auth/logout", "k", other, http.StatusNoContent)
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			srv := newRealtimeServer(t, c)
			access, refresh := signIn(t, srv.URL, "k")
			conn := dialRealtime(t, t.Context(), srv.URL, "k", access)
			defer conn.CloseNow() //nolint:errcheck // best-effort cleanup

			tc.end(t, srv.URL, refresh)

			assert.Equal(t, tc.want, closeCode(t, conn, 3*time.Second))
		})
	}
}

func TestRealtime_open_socket_should_close_at_the_end_of_the_token(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newRealtimeServer(t, c)
	_, playerID := anonymousLoginWithID(t, srv.URL, "k")
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	short, err := signer.Sign(auth.Claims{PlayerID: playerID, TenantID: tenantID, ProjectID: projectID, ExpiresAt: time.Now().Add(2 * time.Second)})
	require.NoError(t, err)
	for name, dial := range map[string]func() *websocket.Conn{
		"headers": func() *websocket.Conn { return dialRealtime(t, t.Context(), srv.URL, "k", short) },
		"ticket":  func() *websocket.Conn { return dialWithNewTicket(t, srv.URL, "k", short) },
	} {
		t.Run(name, func(t *testing.T) {
			conn := dial()
			defer conn.CloseNow() //nolint:errcheck // best-effort cleanup

			assert.Equal(t, websocket.StatusGoingAway, closeCode(t, conn, 6*time.Second))
		})
	}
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

// presenceWorld has two friends. The first reads the presence of the second.
type presenceWorld struct {
	c                  *cluster
	srv                *httptest.Server
	reader, player     string // access tokens
	readerID, playerID int64
}

const testOfflineAfter = 1500 * time.Millisecond

func newPresenceWorld(t *testing.T) *presenceWorld {
	t.Helper()
	return newPresenceWorldWithChecks(t, 100*time.Millisecond)
}

// newPresenceWorldWithChecks sets the time between two checks of the live
// connections. A connection that gets no check for four of them closes, which
// a loaded machine does with a short time.
func newPresenceWorldWithChecks(t *testing.T, heartbeat time.Duration) *presenceWorld {
	t.Helper()
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	w := &presenceWorld{c: c, srv: newRealtimeServerOn(t, c, db.NewPool(c.appPool), ratelimit.NewCacheLimiter(c.cache), heartbeat)}
	w.reader, w.readerID = anonymousLoginWithID(t, w.srv.URL, "k")
	w.player, w.playerID = anonymousLoginWithID(t, w.srv.URL, "k")
	makeFriends(t, c, w.srv.URL, "k", w.readerID, w.reader, w.playerID, w.player)
	return w
}

func (w *presenceWorld) set(t *testing.T, status string) {
	t.Helper()
	resp, body := authedReq(t, http.MethodPut, w.srv.URL+"/v1/presence", "k", w.player, map[string]string{"status": status, "session_id": "gs_1"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
}

// seen is the status and the session that the friend reads.
func (w *presenceWorld) seen(t *testing.T) string {
	t.Helper()
	resp, body := authedReq(t, http.MethodGet, w.srv.URL+"/v1/friends/", "k", w.reader, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var list struct {
		Items []struct {
			Presence struct {
				Status    string `json:"status"`
				SessionID string `json:"session_id"`
			} `json:"presence"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(body, &list))
	require.Len(t, list.Items, 1)
	return list.Items[0].Presence.Status + " " + list.Items[0].Presence.SessionID
}

func TestPresence_of_a_player(t *testing.T) {
	const online, offline = "online gs_1", "offline "
	for name, tc := range map[string]struct {
		act  func(t *testing.T, w *presenceWorld)
		want string
	}{
		"should be offline after the game crashed": {func(t *testing.T, w *presenceWorld) {
			conn := dialRealtime(t, t.Context(), w.srv.URL, "k", w.player)
			w.set(t, "online")
			time.Sleep(500 * time.Millisecond) // some checks of the connection
			_ = conn.CloseNow()
		}, offline},
		"should be offline when the game crashed before the first check": {func(t *testing.T, w *presenceWorld) {
			w.set(t, "online")
			_ = dialRealtime(t, t.Context(), w.srv.URL, "k", w.player).CloseNow()
		}, offline},
		"should be offline when the server crashed": {func(t *testing.T, w *presenceWorld) {
			w.set(t, "online")
			_, err := w.c.bootstrapPool.Exec(t.Context(), `UPDATE presence SET connection_id = 'gone', online_until = now()`)
			require.NoError(t, err)
		}, offline},
		"should stay after a reconnect": {func(t *testing.T, w *presenceWorld) {
			w.set(t, "online")
			_ = dialRealtime(t, t.Context(), w.srv.URL, "k", w.player).CloseNow()
			conn := dialRealtime(t, t.Context(), w.srv.URL, "k", w.player)
			t.Cleanup(func() { _ = conn.CloseNow() })
			go func() { _, _, _ = conn.Read(context.Background()) }()
		}, online},
		"should stay when the player sets it again after a crash with no connection": {func(t *testing.T, w *presenceWorld) {
			w.set(t, "online")
			_ = dialRealtime(t, t.Context(), w.srv.URL, "k", w.player).CloseNow()
			time.Sleep(testOfflineAfter + time.Second)
			w.set(t, "online")
		}, online},
		"should end after a day for a player that never had a connection": {func(t *testing.T, w *presenceWorld) {
			w.set(t, "online")
			_, err := w.c.bootstrapPool.Exec(t.Context(), `UPDATE presence SET updated_at = now() - interval '25 hours'`)
			require.NoError(t, err)
		}, offline},
		"should stay for a player that has no connection": {func(t *testing.T, w *presenceWorld) {
			w.set(t, "online")
		}, online},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPresenceWorld(t)

			tc.act(t, w)
			time.Sleep(testOfflineAfter + time.Second)

			assert.Equal(t, tc.want, w.seen(t))
		})
	}
}

// The write of the check starts while the player is connected, and it ends after
// the write of the close.
func TestPresence_should_go_offline_when_the_connection_closes_during_a_check(t *testing.T) {
	w := newPresenceWorldWithChecks(t, time.Second)
	resp, body := authedReq(t, http.MethodPut, w.srv.URL+"/v1/presence", "k", w.reader, map[string]string{"status": "online"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	w.set(t, "online")
	hold, err := w.c.bootstrapPool.Begin(t.Context())
	require.NoError(t, err)
	defer hold.Rollback(context.Background()) //nolint:errcheck // ends with the commit below
	_, err = hold.Exec(t.Context(), `SELECT 1 FROM presence WHERE player_id = $1 FOR UPDATE`, w.readerID)
	require.NoError(t, err)
	reader := dialRealtime(t, t.Context(), w.srv.URL, "k", w.reader)
	defer reader.CloseNow() //nolint:errcheck // best-effort cleanup
	go func() { _, _, _ = reader.Read(context.Background()) }()
	player := dialRealtime(t, t.Context(), w.srv.URL, "k", w.player)
	require.Eventually(t, func() bool {
		return countSQL(t, w.c, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'UPDATE presence p%'`) > 0
	}, 5*time.Second, 20*time.Millisecond, "the check does not wait")
	_ = player.CloseNow()
	require.Eventually(t, func() bool {
		return countSQL(t, w.c, `SELECT count(*) FROM presence WHERE player_id = $1 AND online_until IS NOT NULL`, w.playerID) > 0
	}, 5*time.Second, 20*time.Millisecond, "the close wrote nothing")

	require.NoError(t, hold.Commit(t.Context()))
	time.Sleep(testOfflineAfter + time.Second)

	assert.Equal(t, "offline ", w.seen(t))
}

func TestPresence_should_tell_the_friends_that_a_player_went_offline(t *testing.T) {
	w := newPresenceWorldWithChecks(t, 5*time.Second)
	friend := dialRealtime(t, t.Context(), w.srv.URL, "k", w.reader)
	defer friend.CloseNow() //nolint:errcheck // best-effort cleanup
	conn := dialRealtime(t, t.Context(), w.srv.URL, "k", w.player)
	w.set(t, "online")
	_ = conn.CloseNow()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var statuses []string
	for range 2 {
		_, data, err := friend.Read(ctx)
		require.NoError(t, err)
		var msg struct {
			Payload struct {
				Status string `json:"status"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &msg))
		statuses = append(statuses, msg.Payload.Status)
	}

	assert.Equal(t, []string{"online", "offline"}, statuses)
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
