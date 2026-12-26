package relay

import (
	"log/slog"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingListener fails some accepts, as a process with no free file
// descriptor does.
type failingListener struct {
	net.Listener
	failures int
}

func (l *failingListener) Accept() (net.Conn, error) {
	if l.failures > 0 {
		l.failures--
		return nil, syscall.EMFILE
	}
	return l.Listener.Accept()
}

func TestStreamListener_should_accept_again_after_an_error(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	l := newStreamListener(&failingListener{Listener: ln, failures: 3}, nil, streamLimits{}, slog.New(slog.DiscardHandler))
	client, err := net.Dial("tcp4", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	conn, err := l.Accept()

	require.NoError(t, err)
	assert.NoError(t, conn.Close())
}

func TestStreamListener_should_end_when_it_is_closed(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	l := newStreamListener(ln, nil, streamLimits{}, slog.New(slog.DiscardHandler))
	time.AfterFunc(50*time.Millisecond, func() { _ = l.Close() })

	_, err = l.Accept()

	assert.ErrorIs(t, err, net.ErrClosed)
}
