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

// fixedAddrConn is a client connection from the same address and port each time.
type fixedAddrConn struct{ net.Conn }

func (fixedAddrConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 40000}
}

func reconnect(t *testing.T, l *streamListener) *streamConn {
	t.Helper()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	return l.admit(fixedAddrConn{server})
}

// Pion knows an allocation by its client address. The end of the old
// connection would delete the allocation of the new one, or lose its own.
func TestStreamListener_should_refuse_a_client_address_while_its_old_connection_is_open(t *testing.T) {
	l := newStreamListener(nil, nil, streamLimits{}, slog.New(slog.DiscardHandler))
	require.NotNil(t, reconnect(t, l))

	assert.Nil(t, reconnect(t, l))
}

func TestStreamListener_should_admit_a_client_address_after_its_old_connection_closed(t *testing.T) {
	l := newStreamListener(nil, nil, streamLimits{}, slog.New(slog.DiscardHandler))
	first := reconnect(t, l)
	require.NoError(t, first.Close())

	assert.NotNil(t, reconnect(t, l))
}
