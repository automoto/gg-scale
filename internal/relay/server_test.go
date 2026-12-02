package relay_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/stun/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/relay"
)

func TestServerCloseIgnoresListenerAlreadyClosedByTurn(t *testing.T) {
	srv, err := relay.NewServer(relay.ServerConfig{
		PublicIP: "127.0.0.1",
		BindAddr: "127.0.0.1",
		BindPort: unusedUDPPort(t),
		Issuer:   relay.NewIssuer("shared-secret", "ggscale", time.Minute),
	})
	require.NoError(t, err)

	require.NoError(t, srv.Close())
}

func TestServerBindsTCPListener(t *testing.T) {
	srv, err := relay.NewServer(relay.ServerConfig{
		PublicIP: "127.0.0.1",
		BindAddr: "127.0.0.1",
		BindPort: unusedUDPPort(t),
		TCPPort:  unusedTCPPort(t),
		Issuer:   relay.NewIssuer("shared-secret", "ggscale", time.Minute),
	})
	require.NoError(t, err)

	require.NoError(t, srv.Close())
}

func TestServerBindsTLSListener(t *testing.T) {
	certFile, keyFile := writeSelfSignedCert(t)
	srv, err := relay.NewServer(relay.ServerConfig{
		PublicIP:    "127.0.0.1",
		BindAddr:    "127.0.0.1",
		BindPort:    unusedUDPPort(t),
		TLSPort:     unusedTCPPort(t),
		TLSCertFile: certFile,
		TLSKeyFile:  keyFile,
		Issuer:      relay.NewIssuer("shared-secret", "ggscale", time.Minute),
	})
	require.NoError(t, err)

	require.NoError(t, srv.Close())
}

func TestServerTLSRejectsMissingCert(t *testing.T) {
	_, err := relay.NewServer(relay.ServerConfig{
		PublicIP:    "127.0.0.1",
		BindAddr:    "127.0.0.1",
		BindPort:    unusedUDPPort(t),
		TLSPort:     unusedTCPPort(t),
		TLSCertFile: "/nonexistent/cert.pem",
		TLSKeyFile:  "/nonexistent/key.pem",
		Issuer:      relay.NewIssuer("shared-secret", "ggscale", time.Minute),
	})
	require.Error(t, err)
}

func TestServerRejectsIPv6PublicIP(t *testing.T) {
	_, err := relay.NewServer(relay.ServerConfig{
		PublicIP: "2001:db8::1",
		BindAddr: "127.0.0.1",
		BindPort: unusedUDPPort(t),
		Issuer:   relay.NewIssuer("shared-secret", "ggscale", time.Minute),
	})
	require.ErrorContains(t, err, "IPv4")
}

func TestServerRejectsHalfSetPortRange(t *testing.T) {
	_, err := relay.NewServer(relay.ServerConfig{
		PublicIP:     "127.0.0.1",
		BindAddr:     "127.0.0.1",
		BindPort:     unusedUDPPort(t),
		RelayMinPort: 50100,
		Issuer:       relay.NewIssuer("shared-secret", "ggscale", time.Minute),
	})
	require.ErrorContains(t, err, "set together")
}

func unusedUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	return conn.LocalAddr().(*net.UDPAddr).Port
}

func unusedTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

// writeSelfSignedCert generates an ephemeral cert/key pair to temp files for
// exercising the TURNS listener path.
func writeSelfSignedCert(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	writeCertPair(t, certFile, keyFile, 1)
	return certFile, keyFile
}

// writeCertPair writes a self-signed cert/key pair with the given serial to
// certFile and keyFile, replacing any existing files.
func writeCertPair(t *testing.T, certFile, keyFile string, serial int64) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "relay-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
}

// fakeClockIssuer returns a 5m-TTL issuer with a 24h max session whose clock
// moves only when advance is called. The clock is atomic because the server
// reads it from its own goroutines.
func fakeClockIssuer(secret string) (iss *relay.Issuer, advance func(time.Duration)) {
	var now atomic.Int64
	now.Store(time.Now().Unix())
	iss = relay.NewIssuer(secret, "ggscale", 5*time.Minute).WithMaxSession(24 * time.Hour)
	relay.SetIssuerClock(iss, func() time.Time { return time.Unix(now.Load(), 0) })
	return iss, func(d time.Duration) { now.Add(int64(d / time.Second)) }
}

func dialRelay(t *testing.T, addr string) (net.PacketConn, net.Addr) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	dst, err := net.ResolveUDPAddr("udp4", addr)
	require.NoError(t, err)
	return conn, dst
}

type dataAttr []byte

func (d dataAttr) AddTo(m *stun.Message) error {
	m.Add(stun.AttrData, d)
	return nil
}

func TestServer_should_keep_an_allocation_alive_past_the_credential_ttl(t *testing.T) {
	const secret = "long-session-test-secret-32-bytes!"
	iss, advance := fakeClockIssuer(secret)
	addr, _ := startLimitedRelay(t, relay.ServerConfig{Issuer: iss})
	conn, dst := dialRelay(t, addr)
	credsA, err := iss.Issue(1, 100)
	require.NoError(t, err)
	realm, nonce, relayedA := allocateRelayed(t, conn, dst, credsA)

	advance(30 * time.Minute)
	refresh := transactSTUN(t, conn, dst, authenticatedRequest(stun.MethodRefresh, credsA, realm, nonce))
	require.Equal(t, stun.ClassSuccessResponse, refresh.Type.Class)

	credsB, err := iss.Issue(1, 200)
	require.NoError(t, err)
	clientB := newTURNClient(t, addr, credsB)
	relayB, err := clientB.Allocate()
	require.NoError(t, err)
	require.NoError(t, clientB.CreatePermission(relayedA))
	peerB := relayB.LocalAddr().(*net.UDPAddr)
	permission := transactSTUN(t, conn, dst, authenticatedRequest(
		stun.MethodCreatePermission, credsA, realm, nonce,
		xorPeerAddress{IP: peerB.IP, Port: peerB.Port},
	))
	require.Equal(t, stun.ClassSuccessResponse, permission.Type.Class)

	send := stun.MustBuild(
		stun.TransactionID,
		stun.NewType(stun.MethodSend, stun.ClassIndication),
		xorPeerAddress{IP: peerB.IP, Port: peerB.Port},
		dataAttr("still relaying"),
		stun.Fingerprint,
	)
	_, err = conn.WriteTo(send.Raw, dst)
	require.NoError(t, err)

	buf := make([]byte, 1500)
	require.NoError(t, relayB.SetReadDeadline(time.Now().Add(3*time.Second)))
	n, _, err := relayB.ReadFrom(buf)
	require.NoError(t, err)
	assert.Equal(t, "still relaying", string(buf[:n]))
}

func TestServer_should_keep_the_tenant_cap_after_the_credential_expires(t *testing.T) {
	const secret = "tenant-cap-session-secret-32-bytes"
	iss, advance := fakeClockIssuer(secret)
	iss.SetTenantCapInCredentials(true)
	addr, _ := startLimitedRelay(t, relay.ServerConfig{MaxAllocationsPerTenant: 2000, Issuer: iss})
	first, err := iss.IssueWithTenantCap(7, 1, capOf(2))
	require.NoError(t, err)
	second, err := iss.IssueWithTenantCap(7, 2, capOf(2))
	require.NoError(t, err)
	conn, dst := dialRelay(t, addr)
	realm, nonce := authenticatedAllocate(t, conn, dst, first)
	require.Equal(t, stun.ClassSuccessResponse, rawAllocate(t, addr, second).Type.Class)

	advance(6 * time.Minute)
	refresh := transactSTUN(t, conn, dst, authenticatedRequest(stun.MethodRefresh, first, realm, nonce))
	require.Equal(t, stun.ClassSuccessResponse, refresh.Type.Class)
	// No cap field, so only the cap recorded from the expired credentials applies.
	fresh, err := iss.Issue(7, 3)
	require.NoError(t, err)

	assert.Equal(t, stun.CodeAllocQuotaReached, errorCode(t, rawAllocate(t, addr, fresh)))
}
