package relay

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultStreamAuthTimeout = 30 * time.Second
	defaultStreamIdleTimeout = 15 * time.Minute

	acceptMinBackoff = 5 * time.Millisecond
	acceptMaxBackoff = time.Second
)

// streamLimits bounds the TCP and TLS client connections of a relay.
type streamLimits struct {
	// auth is the time from the accept to the first valid credential.
	auth time.Duration
	// idle is the longest time between two frames after that.
	idle time.Duration
	// perIP is the most open connections of one client address. 0 = no limit.
	perIP int
}

// streamListener accepts the TURN clients that use TCP or TLS. Pion ends all
// sessions of a listener when one Accept fails and never closes a client that
// does nothing, so both are handled here.
type streamListener struct {
	net.Listener
	tls    *tls.Config // nil for plain TCP
	limits streamLimits
	log    *slog.Logger

	mu    sync.Mutex
	open  map[netip.AddrPort]*streamConn
	perIP map[netip.Addr]int
}

func newStreamListener(ln net.Listener, tlsConfig *tls.Config, limits streamLimits, log *slog.Logger) *streamListener {
	if limits.auth <= 0 {
		limits.auth = defaultStreamAuthTimeout
	}
	if limits.idle <= 0 {
		limits.idle = defaultStreamIdleTimeout
	}
	return &streamListener{
		Listener: ln, tls: tlsConfig, limits: limits, log: log,
		open: make(map[netip.AddrPort]*streamConn), perIP: make(map[netip.Addr]int),
	}
}

// Accept returns an error only when the listener is closed. After another
// error, for example no free file descriptor, it waits and tries again.
func (l *streamListener) Accept() (net.Conn, error) {
	backoff := acceptMinBackoff
	for {
		conn, err := l.Listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil, err
		}
		if err != nil {
			l.log.Warn("relay: accept failed", "err", err, "retry_in", backoff)
			time.Sleep(backoff)
			backoff = min(2*backoff, acceptMaxBackoff)
			continue
		}
		backoff = acceptMinBackoff
		if c := l.admit(conn); c != nil {
			return c, nil
		}
		_ = conn.Close()
	}
}

// admit returns nil when the client address has too many connections. It also
// refuses an address and port whose earlier connection is not closed yet: pion
// finds an allocation by that address, and deletes it just before it closes
// the connection, so two connections would lose or delete each other's
// allocation. The client can connect again a moment later.
func (l *streamListener) admit(conn net.Conn) *streamConn {
	client, ok := addrPort(conn.RemoteAddr())
	if !ok {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[client] != nil {
		return nil
	}
	if l.limits.perIP > 0 && l.perIP[client.Addr()] >= l.limits.perIP {
		return nil
	}
	if l.tls != nil {
		// The handshake runs in the first Read, under its deadline.
		conn = tls.Server(conn, l.tls)
	}
	c := &streamConn{
		Conn: conn, frames: bufio.NewReaderSize(conn, maxRelayPacket),
		authBy: time.Now().Add(l.limits.auth), idle: l.limits.idle,
		release: func() { l.remove(client) },
	}
	l.open[client] = c
	l.perIP[client.Addr()]++
	return c
}

func (l *streamListener) remove(client netip.AddrPort) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.open, client)
	l.perIP[client.Addr()]--
	if l.perIP[client.Addr()] == 0 {
		delete(l.perIP, client.Addr())
	}
}

// signedIn ends the sign-in time limit of the client connection.
func (l *streamListener) signedIn(client net.Addr) {
	addr, ok := addrPort(client)
	if !ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.open[addr]; c != nil {
		c.signedIn.Store(true)
	}
}

var errStreamFrame = errors.New("relay: not a TURN frame, or too large")

// streamConn is one client connection. Each Read returns one whole TURN frame:
// pion calls itself again for each partial read, so a client that sends single
// bytes could make it hold megabytes of stack.
type streamConn struct {
	net.Conn
	frames   *bufio.Reader
	authBy   time.Time
	idle     time.Duration
	signedIn atomic.Bool

	once    sync.Once
	release func()
}

func (c *streamConn) Read(p []byte) (int, error) {
	deadline := c.authBy
	if c.signedIn.Load() {
		deadline = time.Now().Add(c.idle)
	}
	if err := c.SetReadDeadline(deadline); err != nil {
		return 0, err
	}
	header, err := c.frames.Peek(4)
	if err != nil {
		return 0, err
	}
	size, ok := frameSize(header)
	if !ok || size > len(p) {
		return 0, errStreamFrame
	}
	return io.ReadFull(c.frames, p[:size])
}

// frameSize reads the frame size from the first four bytes. The first two bits
// are 00 for a STUN message, which has a header of 20 bytes, and 01 for
// ChannelData, which is padded to four bytes.
func frameSize(header []byte) (int, bool) {
	length := int(binary.BigEndian.Uint16(header[2:4]))
	switch header[0] >> 6 {
	case 0:
		return length + 20, true
	case 1:
		return (length+3)/4*4 + 4, true
	default:
		return 0, false
	}
}

func (c *streamConn) Close() error {
	c.once.Do(c.release)
	return c.Conn.Close()
}

// addrPort returns the address of a UDP or TCP address, with IPv4 in its short
// form.
func addrPort(addr net.Addr) (netip.AddrPort, bool) {
	var ap netip.AddrPort
	switch a := addr.(type) {
	case *net.TCPAddr:
		ap = a.AddrPort()
	case *net.UDPAddr:
		ap = a.AddrPort()
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), ap.IsValid()
}
