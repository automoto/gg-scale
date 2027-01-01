package agones_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// A credential replace gives the connection a newer version: the streams of
// the older version end, so no watch runs on the replaced credentials.
func TestClientCache_should_close_watch_streams_when_a_newer_version_arrives(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ch, err := be.Watch(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "tenant-ns/gs-1")
	require.NoError(t, err)
	<-ch

	require.NoError(t, be.HealthCheck(ctx, connTo(c, 9, 2, "tok-new", "tenant-ns")))

	assert.True(t, closedBefore(ch, ctx), "the watch of the older version still runs")
}

func TestForgetConnection_should_close_the_watch_streams_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ch, err := be.Watch(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "tenant-ns/gs-1")
	require.NoError(t, err)
	<-ch

	require.NoError(t, be.ForgetConnection(ctx, 9))

	assert.True(t, closedBefore(ch, ctx), "the watch still runs after the connection was forgotten")
}

// A watch of an older version than the cached client would run on replaced
// credentials: it is refused before it sends a request.
func TestWatch_should_refuse_a_version_older_than_the_cached_client(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	require.NoError(t, be.HealthCheck(t.Context(), connTo(c, 9, 2, "tok-new", "tenant-ns")))

	_, err := be.Watch(t.Context(), connTo(c, 9, 1, "tok-old", "tenant-ns"), 1, "tenant-ns/gs-1")

	assert.Equal(t, []any{fleet.ErrConnectionPlugin, 1}, []any{classOf(err), len(c.snapshot())})
}

// otherValues is conn with one more allow-list entry: the same server, other
// values, so the call gets a client that is not cached.
func otherValues(conn *fleet.Connection) *fleet.Connection {
	conn.AllowedCIDRs = append(conn.AllowedCIDRs, "192.0.2.0/24")
	return conn
}

func TestForgetConnection_should_close_a_watch_on_a_client_that_is_not_cached(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, be.HealthCheck(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns")))
	ch, err := be.Watch(ctx, otherValues(connTo(c, 9, 1, tenantToken, "tenant-ns")), 1, "tenant-ns/gs-1")
	require.NoError(t, err)
	<-ch

	require.NoError(t, be.ForgetConnection(ctx, 9))

	assert.True(t, closedBefore(ch, ctx), "the watch still runs after the connection was forgotten")
}

func TestConnection_newer_version_should_close_a_watch_on_a_client_that_is_not_cached(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, be.HealthCheck(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns")))
	ch, err := be.Watch(ctx, otherValues(connTo(c, 9, 1, tenantToken, "tenant-ns")), 1, "tenant-ns/gs-1")
	require.NoError(t, err)
	<-ch

	require.NoError(t, be.HealthCheck(ctx, connTo(c, 9, 2, "tok-new", "tenant-ns")))

	assert.True(t, closedBefore(ch, ctx), "the watch of the replaced values still runs")
}

// closedBefore reports whether ch closes within 5 seconds and before ctx
// ends. The fake cluster holds a watch open for longer.
func closedBefore(ch <-chan fleet.StatusUpdate, ctx context.Context) bool {
	limit := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return true
			}
		case <-limit:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// A connection opened under one allow-list is never used for a call with
// another one, also to the same server.
func TestConnection_should_not_reuse_a_connection_opened_under_another_allow_list(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	require.NoError(t, be.HealthCheck(t.Context(), connTo(c, 1, 1, tenantToken, "tenant-ns")))
	other := connTo(c, 2, 1, tenantToken, "tenant-ns")
	other.AllowedCIDRs = nil

	err := be.HealthCheck(t.Context(), other)

	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 1}, []any{classOf(err), c.connCount()})
}

func TestConnection_should_not_use_the_cached_client_for_another_allow_list_of_the_same_version(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	require.NoError(t, be.HealthCheck(t.Context(), connTo(c, 1, 1, tenantToken, "tenant-ns")))
	same := connTo(c, 1, 1, tenantToken, "tenant-ns")
	same.AllowedCIDRs = nil

	err := be.HealthCheck(t.Context(), same)

	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 1}, []any{classOf(err), c.connCount()})
}

func TestConnection_should_send_the_new_token_after_a_replace(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	require.NoError(t, be.HealthCheck(t.Context(), connTo(c, 1, 1, "tok-old", "tenant-ns")))

	require.NoError(t, be.HealthCheck(t.Context(), connTo(c, 1, 2, "tok-new", "tenant-ns")))

	reqs := c.snapshot()
	assert.Equal(t, []string{"Bearer tok-old", "Bearer tok-new"}, []string{reqs[0].auth, reqs[1].auth})
}

// A connection test never uses or fills the cache.
func TestTestConnection_should_not_use_the_cached_client(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	require.NoError(t, be.HealthCheck(t.Context(), connTo(c, 1, 1, tenantToken, "tenant-ns")))
	conns := c.connCount()

	_, err := be.TestConnection(t.Context(), connTo(c, 1, 1, tenantToken, "tenant-ns"))

	require.NoError(t, err)
	assert.Equal(t, conns+1, c.connCount())
}
