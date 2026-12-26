//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staysOpen reports whether the socket is open for the full wait. The test
// server checks each socket every 100 ms.
func staysOpen(ctx context.Context, conn *websocket.Conn, wait time.Duration) bool {
	readCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	_, _, err := conn.Read(readCtx)
	return errors.Is(err, context.DeadlineExceeded)
}

// The key that opened the socket is revoked.
func TestRealtime_should_close_an_open_socket_when_its_api_key_is_revoked(t *testing.T) {
	// Arrange
	c := startCluster(t)
	ctx := context.Background()
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ws-revoke")
	srv := newRealtimeServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ws-revoke")
	conn := dialRealtime(t, ctx, srv.URL, "key-ws-revoke", tok)
	defer conn.CloseNow() //nolint:errcheck // best-effort cleanup

	// Act
	_, err := c.bootstrapPool.Exec(ctx, `UPDATE api_keys SET revoked_at = now() WHERE tenant_id = $1`, tenantID)
	require.NoError(t, err)

	// Assert
	assert.False(t, staysOpen(ctx, conn, 5*time.Second), "the socket of a revoked key is still open after 50 checks")
}

// Control: the same socket closes when the tenant is disabled.
func TestRealtime_control_should_close_an_open_socket_when_its_tenant_is_disabled(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-ws-control")
	srv := newRealtimeServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "key-ws-control")
	conn := dialRealtime(t, ctx, srv.URL, "key-ws-control", tok)
	defer conn.CloseNow() //nolint:errcheck // best-effort cleanup

	_, err := c.bootstrapPool.Exec(ctx, `UPDATE tenants SET disabled_at = now(), disabled_by = 'platform' WHERE id = $1`, tenantID)
	require.NoError(t, err)

	assert.False(t, staysOpen(ctx, conn, 5*time.Second))
}
