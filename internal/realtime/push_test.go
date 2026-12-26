package realtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openSockets registers n real WebSocket connections (players 1..n) on a hub
// and returns the clients.
func openSockets(t *testing.T, hub *Hub, n int) []*websocket.Conn {
	t.Helper()
	next := make(chan int64, n)
	registered := make(chan struct{}, n)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow() //nolint:errcheck // best-effort cleanup
		defer hub.Register(1, <-next, &wsWriter{ws: conn})()
		registered <- struct{}{}
		_, _, _ = conn.Read(context.Background())
	}))
	t.Cleanup(srv.Close)
	clients := make([]*websocket.Conn, 0, n)
	for i := range n {
		next <- int64(i + 1)
		c, resp, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		require.NoError(t, err)
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		<-registered
		t.Cleanup(func() { _ = c.CloseNow() })
		clients = append(clients, c)
	}
	return clients
}

// received counts the clients that get a message.
func received(clients []*websocket.Conn) int {
	results := make(chan bool, len(clients))
	for _, c := range clients {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _, err := c.Read(ctx)
			results <- err == nil
		}()
	}
	n := 0
	for range clients {
		if <-results {
			n++
		}
	}
	return n
}

func TestHubPush_should_reach_all_players_when_the_request_of_the_sender_has_ended(t *testing.T) {
	const n = 100
	hub := NewHub()
	clients := openSockets(t, hub, n)
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_ = hub.PushMany(ctx, 1, ids, Message{Type: "presence"})

	assert.Equal(t, n, received(clients))
}

func TestHubSend_should_not_close_the_socket_when_the_context_of_the_sender_has_ended(t *testing.T) {
	hub := NewHub()
	clients := openSockets(t, hub, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_ = hub.Send(ctx, 1, 1, Message{Type: "matchmaker_matched"})

	assert.Equal(t, 1, received(clients))
}

// stuckWriter is a socket whose peer does not read: Write returns only when
// the write time ends.
type stuckWriter struct{}

func (stuckWriter) Write(ctx context.Context, _ []byte) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	<-ctx.Done()
	return ctx.Err()
}

func (stuckWriter) Close() error { return nil }

type notingWriter struct{ got chan struct{} }

func (w notingWriter) Write(context.Context, []byte) error {
	w.got <- struct{}{}
	return nil
}

func (notingWriter) Close() error { return nil }

func TestHubPush_should_reach_a_healthy_player_when_two_other_sockets_are_stuck(t *testing.T) {
	hub := NewHub()
	healthy := notingWriter{got: make(chan struct{}, 1)}
	defer hub.Register(1, 1, stuckWriter{})()
	defer hub.Register(1, 2, stuckWriter{})()
	defer hub.Register(1, 3, healthy)()

	go func() { _ = hub.PushMany(context.Background(), 1, []int64{1, 2, 3}, Message{Type: "presence"}) }()

	select {
	case <-healthy.got:
	case <-time.After(2 * time.Second):
		assert.Fail(t, "the healthy player did not get the event")
	}
}
