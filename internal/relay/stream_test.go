package relay

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	pionturn "github.com/pion/turn/v5"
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

// A write to a client that does not read must not wait for ever: pion answers
// in its read loop, so the time limits of the reads would not run.
func TestStreamConn_should_close_when_the_client_does_not_read(t *testing.T) {
	l := newStreamListener(nil, nil, streamLimits{write: 50 * time.Millisecond}, slog.New(slog.DiscardHandler))
	server, client := net.Pipe()
	conn := l.admit(fixedAddrConn{server})
	time.AfterFunc(5*time.Second, func() { _ = client.Close() })

	_, err := conn.Write([]byte("answer"))

	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	_, err = conn.Read(make([]byte, 1500))
	assert.ErrorIs(t, err, io.ErrClosedPipe)
}

// A client can send many frames at once and take a long time for each answer.
func TestStreamConn_should_end_at_the_sign_in_limit_with_frames_in_its_buffer(t *testing.T) {
	l := newStreamListener(nil, nil, streamLimits{auth: 100 * time.Millisecond}, slog.New(slog.DiscardHandler))
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	conn := l.admit(fixedAddrConn{server})
	frame := stun.MustBuild(stun.TransactionID, stun.BindingRequest).Raw
	go func() { _, _ = client.Write(bytes.Repeat(frame, 2)) }()
	_, err := conn.Read(make([]byte, 1500))
	require.NoError(t, err)
	time.Sleep(150 * time.Millisecond)

	_, err = conn.Read(make([]byte, 1500))

	assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
}

// A long session binds channels to many addresses, one after the other.
func TestPermissionRegistry_should_forget_a_peer_whose_channel_ended(t *testing.T) {
	sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	r := newPermissionRegistry()
	c := r.wrap(sock).(*permittedConn)
	defer func() { _ = c.Close() }()
	var h pionturn.EventHandler
	r.addEvents(&h)
	peer := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1000}
	h.OnChannelCreated(nil, nil, "", "", "", sock.LocalAddr(), peer, 0x4000)

	h.OnChannelDeleted(nil, nil, "", "", "", sock.LocalAddr(), peer, 0x4000)

	assert.Empty(t, c.channels)
	assert.Zero(t, c.bound)
}

func TestLogger_should_limit_the_lines_that_a_stranger_can_cause(t *testing.T) {
	for name, write := range map[string]func(logging.LeveledLogger, string){
		"info":  logging.LeveledLogger.Info,
		"warn":  logging.LeveledLogger.Warn,
		"error": logging.LeveledLogger.Error,
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			log := newSlogLoggerFactory(slog.New(slog.NewTextHandler(&buf, nil))).NewLogger("turn")

			for range 1000 {
				write(log, "bad packet")
			}

			assert.LessOrEqual(t, bytes.Count(buf.Bytes(), []byte("\n")), logBurst+1)
		})
	}
}

// Pion has two writers for one client. The second must not move the deadline
// of the first.
func TestStreamConn_should_close_in_time_when_two_goroutines_write(t *testing.T) {
	const limit = 400 * time.Millisecond
	l := newStreamListener(nil, nil, streamLimits{write: limit}, slog.New(slog.DiscardHandler))
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	conn := l.admit(fixedAddrConn{server})
	time.AfterFunc(limit*3/4, func() { _, _ = conn.Write([]byte("second")) })
	start := time.Now()

	_, err := conn.Write([]byte("first"))

	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	assert.Less(t, time.Since(start), limit*3/2)
}
