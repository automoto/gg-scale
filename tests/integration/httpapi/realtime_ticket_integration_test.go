//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/ratelimit"
)

func realtimeTicket(t *testing.T, srvURL, apiKey, sessionToken string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srvURL+"/v1/ws/ticket", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("X-Session-Token", sessionToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var body struct {
		Ticket string `json:"ticket"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.NotEmpty(t, body.Ticket)
	return body.Ticket
}

// dialWithTicket opens /v1/ws the way a browser does: no auth headers, the
// ticket in the URL. It returns the HTTP status of the handshake.
func dialWithTicket(t *testing.T, srvURL, ticket string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/v1/ws?ticket=" + url.QueryEscape(ticket)
	conn, resp, err := websocket.Dial(ctx, wsURL, nil)
	if conn != nil {
		_ = conn.CloseNow()
	}
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err == nil {
		return http.StatusSwitchingProtocols
	}
	require.NotNil(t, resp, "dial error without a response: %v", err)
	return resp.StatusCode
}

// dialWithNewTicket opens a socket with a ticket of the session.
func dialWithNewTicket(t *testing.T, srvURL, apiKey, sessionToken string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(srvURL, "http") + "/v1/ws?ticket=" + realtimeTicket(t, srvURL, apiKey, sessionToken)
	conn, resp, err := websocket.Dial(t.Context(), url, nil)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	require.NoError(t, err)
	return conn
}

func TestRealtimeTicket_opens_a_socket_without_headers(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-ok")
	srv := newRealtimeServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ticket-ok")

	status := dialWithTicket(t, srv.URL, realtimeTicket(t, srv.URL, "key-ticket-ok", tok))

	assert.Equal(t, http.StatusSwitchingProtocols, status)
}

func TestRealtimeTicket_works_only_once(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-once")
	srv := newRealtimeServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ticket-once")
	ticket := realtimeTicket(t, srv.URL, "key-ticket-once", tok)
	require.Equal(t, http.StatusSwitchingProtocols, dialWithTicket(t, srv.URL, ticket))

	status := dialWithTicket(t, srv.URL, ticket)

	assert.Equal(t, http.StatusUnauthorized, status)
}

func TestRealtimeTicket_refuses_unknown_and_expired_tickets(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-exp")
	srv := newRealtimeServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ticket-exp")
	expired := realtimeTicket(t, srv.URL, "key-ticket-exp", tok)
	_, err := c.bootstrapPool.Exec(context.Background(), `UPDATE realtime_tickets SET expires_at = now() - interval '1 second'`)
	require.NoError(t, err)

	got := []int{dialWithTicket(t, srv.URL, "not-a-ticket"), dialWithTicket(t, srv.URL, expired)}

	assert.Equal(t, []int{http.StatusUnauthorized, http.StatusUnauthorized}, got)
}

func TestRealtimeTicket_is_refused_after_key_revoke(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-rev")
	srv := newRealtimeServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ticket-rev")
	ticket := realtimeTicket(t, srv.URL, "key-ticket-rev", tok)
	_, err := c.bootstrapPool.Exec(context.Background(), `UPDATE api_keys SET revoked_at = now() WHERE tenant_id = $1`, tenantID)
	require.NoError(t, err)

	status := dialWithTicket(t, srv.URL, ticket)

	assert.Equal(t, http.StatusForbidden, status)
}

func TestRealtimeTicket_is_refused_after_session_epoch_bump(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-epoch")
	srv := newRealtimeServer(t, c)
	tok, playerID := anonymousLoginWithID(t, srv.URL, "key-ticket-epoch")
	ticket := realtimeTicket(t, srv.URL, "key-ticket-epoch", tok)
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET session_epoch = session_epoch + 1 WHERE id = $1`, playerID)
	require.NoError(t, err)

	status := dialWithTicket(t, srv.URL, ticket)

	assert.Equal(t, http.StatusUnauthorized, status)
}

// frozenLimiter is a token bucket that does not refill, so a test of a
// budget does not depend on the clock.
type frozenLimiter struct {
	mu    sync.Mutex
	spent map[string]float64
}

func newFrozenLimiter() *frozenLimiter {
	return &frozenLimiter{spent: map[string]float64{}}
}

func (l *frozenLimiter) Allow(_ context.Context, key string, _, burst float64) (ratelimit.Decision, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.spent[key]+1 > burst {
		return ratelimit.Decision{RetryAfter: time.Second}, nil
	}
	l.spent[key]++
	return ratelimit.Decision{Allowed: true}, nil
}

func (l *frozenLimiter) Refund(_ context.Context, key string, _, _ float64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.spent[key]--
	return nil
}

// sendWrongTickets sends n wrong tickets from the address of the test
// client. The server must refuse each one with a 401.
func sendWrongTickets(t *testing.T, srvURL string, n int) {
	t.Helper()
	for range n {
		require.Equal(t, http.StatusUnauthorized, dialWithTicket(t, srvURL, "not-a-ticket"))
	}
}

func TestRealtimeTicket_should_refuse_a_wrong_ticket_with_429_after_the_unknown_key_budget_is_used(t *testing.T) {
	// Arrange
	c := startCluster(t)
	srv := newRealtimeServerWithLimiter(t, c, newFrozenLimiter())
	sendWrongTickets(t, srv.URL, int(ratelimit.BadKeyBurst))

	// Act
	status := dialWithTicket(t, srv.URL, "not-a-ticket")

	// Assert
	assert.Equal(t, http.StatusTooManyRequests, status)
}

// No lookup runs for an address over its budget, so a valid ticket stays in
// the table for a later try.
func TestRealtimeTicket_should_not_look_up_a_ticket_when_the_address_is_over_the_budget(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-budget")
	srv := newRealtimeServerWithLimiter(t, c, newFrozenLimiter())
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ticket-budget")
	ticket := realtimeTicket(t, srv.URL, "key-ticket-budget", tok)
	sendWrongTickets(t, srv.URL, int(ratelimit.BadKeyBurst))

	// Act
	status := dialWithTicket(t, srv.URL, ticket)

	// Assert
	var left int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(), `SELECT count(*) FROM realtime_tickets`).Scan(&left))
	assert.Equal(t, []int{http.StatusTooManyRequests, 1}, []int{status, left})
}

func TestRealtimeTicket_should_share_one_budget_with_unknown_api_keys(t *testing.T) {
	// Arrange
	c := startCluster(t)
	srv := newRealtimeServerWithLimiter(t, c, newFrozenLimiter())
	for range int(ratelimit.BadKeyBurst) {
		resp, _ := doJSON(t, http.MethodGet, srv.URL+"/v1/ws", "not-an-api-key", nil)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	}

	// Act
	status := dialWithTicket(t, srv.URL, "not-a-ticket")

	// Assert
	assert.Equal(t, http.StatusTooManyRequests, status)
}

// One token of the budget is left before the valid ticket. The wrong ticket
// after it gets a 401, not a 429, so the valid ticket spent nothing.
func TestRealtimeTicket_should_not_charge_a_valid_ticket_to_the_unknown_key_budget(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-free")
	srv := newRealtimeServerWithLimiter(t, c, newFrozenLimiter())
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ticket-free")
	ticket := realtimeTicket(t, srv.URL, "key-ticket-free", tok)
	sendWrongTickets(t, srv.URL, int(ratelimit.BadKeyBurst)-1)
	require.Equal(t, http.StatusSwitchingProtocols, dialWithTicket(t, srv.URL, ticket))

	// Act
	status := dialWithTicket(t, srv.URL, "not-a-ticket")

	// Assert
	assert.Equal(t, http.StatusUnauthorized, status)
}

// A limiter that cannot give a token back gives no unknown-key budget.
func TestRealtimeTicket_should_open_a_socket_when_the_limiter_cannot_refund(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-norefund")
	lim := struct{ ratelimit.Limiter }{ratelimit.NewCacheLimiter(c.cache)}
	srv := newRealtimeServerWithLimiter(t, c, lim)
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ticket-norefund")
	ticket := realtimeTicket(t, srv.URL, "key-ticket-norefund", tok)

	// Act
	status := dialWithTicket(t, srv.URL, ticket)

	// Assert
	assert.Equal(t, http.StatusSwitchingProtocols, status)
}

func TestRealtimeTicket_requires_player_session(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ticket-nosess")
	srv := newRealtimeServer(t, c)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/ws/ticket", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer key-ticket-nosess")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}
