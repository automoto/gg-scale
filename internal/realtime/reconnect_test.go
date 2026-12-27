package realtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/playerauth"
)

// blockedWriter is a socket with a full send buffer. entered closes when a write
// starts.
type blockedWriter struct {
	entered chan struct{}
	release chan struct{}
}

func (w blockedWriter) Write(context.Context, []byte) error {
	close(w.entered)
	<-w.release
	return assert.AnError
}

func (blockedWriter) Close() error { return nil }

// frameWriter keeps the frames that it gets.
type frameWriter struct {
	mu     sync.Mutex
	frames []string
}

func (w *frameWriter) Write(_ context.Context, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.frames = append(w.frames, string(data))
	return nil
}

func (*frameWriter) Close() error { return nil }

func (w *frameWriter) got() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.frames...)
}

func TestHub_should_send_waiting_events_to_the_new_socket_when_the_old_one_is_stuck(t *testing.T) {
	t.Parallel()
	hub := NewHub()
	old := blockedWriter{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(old.release)
	hub.Register(1, 1, old)
	push := func(kind string) {
		require.NoError(t, hub.Push(context.Background(), 1, 1, Message{Type: kind}))
	}
	push("first")
	<-old.entered
	push("second")
	fresh := &frameWriter{}

	defer hub.Register(1, 1, fresh)()
	push("third")

	assert.Eventually(t, func() bool { return len(fresh.got()) == 2 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, []string{`{"type":"second"}`, `{"type":"third"}`}, fresh.got())
}

// The first client is connected but does not read, like a phone that lost its
// network.
func TestServeWS_new_socket_should_answer_a_ping_when_the_old_client_is_silent(t *testing.T) {
	t.Parallel()
	hub := NewHub()
	serve := ServeWS(Options{Hub: hub, HeartbeatInterval: time.Hour})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serve(w, r.WithContext(playerauth.WithID(db.WithTenant(r.Context(), 1), 1)))
	}))
	t.Cleanup(srv.Close)
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil) //nolint:bodyclose // the library closes it
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.CloseNow() })
		return c
	}
	dial()
	require.Eventually(t, func() bool { return hub.Count() == 1 }, time.Second, time.Millisecond)
	second := dial()
	second.CloseRead(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	assert.NoError(t, second.Ping(ctx))
}

// The goroutine of the old socket can hold one event when the player connects
// again. The new socket must not get it after a later event.
func TestHub_should_not_send_an_event_of_the_old_socket_to_the_new_one(t *testing.T) {
	t.Parallel()
	hub := NewHub()
	old, newest := &frameWriter{}, &frameWriter{}
	hub.Register(1, 1, old)
	key := connKey{1, 1}
	hub.mu.Lock()
	hub.enqueueLocked(context.Background(), key, []byte("first"))
	q := hub.queues[key]
	for range 1000 {
		if len(q) == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	hub.writers[key] = newest
	hub.moveQueue(key)
	hub.enqueueLocked(context.Background(), key, []byte("second"))
	hub.mu.Unlock()

	assert.Eventually(t, func() bool { return len(old.got())+len(newest.got()) == 2 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, []string{"second"}, newest.got())
}

// The player disconnects after the push looked for the socket.
func TestHub_should_drop_an_event_for_a_player_that_just_disconnected(t *testing.T) {
	t.Parallel()
	hub := NewHub()

	hub.enqueueRelayed(context.Background(), connKey{1, 1}, []byte("late"))

	hub.mu.Lock()
	defer hub.mu.Unlock()
	assert.Empty(t, hub.queues)
}
