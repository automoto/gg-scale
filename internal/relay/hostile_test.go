package relay_test

import (
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/relay"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// startStreamRelay starts a relay with TURN over TCP and returns that address.
func startStreamRelay(t *testing.T, cfg relay.ServerConfig) (string, *relay.Server) {
	t.Helper()
	cfg.TCPPort = freeTCPPort(t)
	cfg.Issuer = testIssuer()
	_, srv := startLimitedRelay(t, cfg)
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.TCPPort)), srv
}

func testIssuer() *relay.Issuer {
	return relay.NewIssuer(strings.Repeat("s", 32), "ggscale", time.Minute)
}

func dialStream(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp4", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func closedWithin(t *testing.T, c net.Conn, limit time.Duration) bool {
	t.Helper()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(limit)))
	_, err := io.Copy(io.Discard, c)
	return err == nil
}

func TestRelayStream_should_close_a_connection_that_does_not_sign_in(t *testing.T) {
	for name, send := range map[string][]byte{
		"silent":         nil,
		"only a binding": stun.MustBuild(stun.TransactionID, stun.BindingRequest).Raw,
	} {
		t.Run(name, func(t *testing.T) {
			addr, _ := startStreamRelay(t, relay.ServerConfig{StreamAuthTimeout: 300 * time.Millisecond})
			c := dialStream(t, addr)
			_, err := c.Write(send)
			require.NoError(t, err)

			assert.True(t, closedWithin(t, c, 3*time.Second))
		})
	}
}

func TestRelayStream_should_keep_a_signed_in_connection_after_the_sign_in_limit(t *testing.T) {
	addr, srv := startStreamRelay(t, relay.ServerConfig{StreamAuthTimeout: 300 * time.Millisecond})
	creds, err := testIssuer().Issue(1, 1)
	require.NoError(t, err)
	_, err = newTURNStreamClient(t, addr, creds, false).Allocate()
	require.NoError(t, err)

	assert.Never(t, func() bool { return srv.ActiveAllocations() == 0 }, time.Second, 50*time.Millisecond)
}

func TestRelayStream_should_close_a_signed_in_connection_that_goes_idle(t *testing.T) {
	addr, srv := startStreamRelay(t, relay.ServerConfig{StreamIdleTimeout: 300 * time.Millisecond})
	creds, err := testIssuer().Issue(1, 1)
	require.NoError(t, err)
	_, err = newTURNStreamClient(t, addr, creds, false).Allocate()
	require.NoError(t, err)

	assert.Eventually(t, func() bool { return srv.ActiveAllocations() == 0 }, 3*time.Second, 20*time.Millisecond)
}

func TestRelayStream_should_limit_the_connections_of_one_address(t *testing.T) {
	addr, _ := startStreamRelay(t, relay.ServerConfig{MaxStreamsPerIP: 2})
	first := dialStream(t, addr)
	second := dialStream(t, addr)
	time.Sleep(100 * time.Millisecond)

	assert.True(t, closedWithin(t, dialStream(t, addr), 3*time.Second), "over the limit")

	_ = first.Close()
	_ = second.Close()
	time.Sleep(100 * time.Millisecond)
	assert.False(t, closedWithin(t, dialStream(t, addr), 300*time.Millisecond), "after the others left")
}

func TestRelayStream_should_not_grow_its_memory_with_each_partial_read(t *testing.T) {
	addr, _ := startStreamRelay(t, relay.ServerConfig{})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const conns = 4
	done := make(chan error, conns)
	for range conns {
		c := dialStream(t, addr)
		go func() {
			// The start of a frame that never ends.
			_, err := c.Write([]byte{0x40, 0x00, 0x05, 0x00})
			for i := 0; i < 1200 && err == nil; i++ {
				_, err = c.Write([]byte{0})
				time.Sleep(200 * time.Microsecond)
			}
			done <- err
		}()
	}
	for range conns {
		require.NoError(t, <-done)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)

	assert.Less(t, (after.StackInuse-min(before.StackInuse, after.StackInuse))/conns, uint64(65536))
}

func TestRelayStream_should_close_a_frame_that_is_too_large(t *testing.T) {
	addr, _ := startStreamRelay(t, relay.ServerConfig{})
	c := dialStream(t, addr)
	_, err := c.Write([]byte{0x40, 0x00, 0xff, 0xff, 0, 0, 0, 0})
	require.NoError(t, err)

	assert.True(t, closedWithin(t, c, 3*time.Second))
}

func TestRelayStream_should_close_after_a_failed_tls_handshake(t *testing.T) {
	cert, key := writeSelfSignedCert(t)
	port := freeTCPPort(t)
	startLimitedRelay(t, relay.ServerConfig{TLSPort: port, TLSCertFile: cert, TLSKeyFile: key, Issuer: testIssuer()})
	c := dialStream(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	_, err := c.Write(make([]byte, 64))
	require.NoError(t, err)

	assert.True(t, closedWithin(t, c, 3*time.Second))
}

func TestRelay_should_not_count_packets_of_a_stranger_as_player_traffic(t *testing.T) {
	addr, srv := startLimitedRelay(t, relay.ServerConfig{AllocationMaxBPS: 2000000, Issuer: testIssuer()})
	creds, err := testIssuer().Issue(1, 1)
	require.NoError(t, err)
	client := newTURNClient(t, addr, creds)
	alloc, err := client.Allocate()
	require.NoError(t, err)
	// The permission is for the address, so the stranger needs another one.
	require.NoError(t, client.CreatePermission(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 9), Port: 1}))
	stranger, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = stranger.Close() })

	for range 500 {
		_, err := stranger.WriteTo(make([]byte, 1000), alloc.LocalAddr())
		require.NoError(t, err)
	}
	time.Sleep(200 * time.Millisecond)

	assert.Zero(t, srv.BandwidthDropped())
}

func TestRelay_should_limit_the_permissions_of_one_allocation(t *testing.T) {
	addr, _ := startLimitedRelay(t, relay.ServerConfig{MaxPermissions: 3, Issuer: testIssuer()})
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	dst, err := net.ResolveUDPAddr("udp4", addr)
	require.NoError(t, err)
	creds, err := testIssuer().Issue(1, 1)
	require.NoError(t, err)
	realm, nonce := authenticatedAllocate(t, conn, dst, creds)
	permit := func(last byte) stun.MessageClass {
		peer := xorPeerAddress{IP: net.IP{10, 0, 0, last}, Port: 1}
		return transactSTUN(t, conn, dst, authenticatedRequest(stun.MethodCreatePermission, creds, realm, nonce, peer)).Type.Class
	}

	got := []stun.MessageClass{permit(1), permit(2), permit(3), permit(4), permit(1)}

	ok, refused := stun.ClassSuccessResponse, stun.ClassErrorResponse
	assert.Equal(t, []stun.MessageClass{ok, ok, ok, refused, ok}, got)
}

type channelNumber uint16

func (n channelNumber) AddTo(m *stun.Message) error {
	m.Add(stun.AttrChannelNumber, []byte{byte(n >> 8), byte(n), 0, 0})
	return nil
}

func TestRelay_should_limit_the_channels_of_one_allocation(t *testing.T) {
	addr, _ := startLimitedRelay(t, relay.ServerConfig{MaxPermissions: 2, Issuer: testIssuer()})
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	dst, err := net.ResolveUDPAddr("udp4", addr)
	require.NoError(t, err)
	creds, err := testIssuer().Issue(1, 1)
	require.NoError(t, err)
	realm, nonce := authenticatedAllocate(t, conn, dst, creds)

	bound := 0
	for i := range 20 {
		peer := xorPeerAddress{IP: net.IP{10, 0, 0, 1}, Port: 1024 + i}
		resp := transactSTUN(t, conn, dst, authenticatedRequest(stun.MethodChannelBind, creds, realm, nonce, channelNumber(0x4000+i), peer))
		if resp.Type.Class == stun.ClassSuccessResponse {
			bound++
		}
	}

	assert.Equal(t, 8, bound)
}
