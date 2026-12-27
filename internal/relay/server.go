package relay

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	pionturn "github.com/pion/turn/v5"

	"github.com/automoto/gg-scale/internal/lifecycle"
)

// ServerConfig wires NewServer. PublicIP is the address peers connect to;
// BindPort is the local UDP port the listener binds (default 3478). TCPPort
// and TLSPort are optional TURN/TCP and TURNS/TLS transports (0 = off) so
// clients behind UDP-blocking firewalls can still reach the relay.
type ServerConfig struct {
	PublicIP    string
	BindAddr    string // host portion of the bind address; empty -> 0.0.0.0
	BindPort    int    // UDP port
	TCPPort     int    // TURN-over-TCP port; 0 disables
	TLSPort     int    // TURNS (TLS) port; 0 disables
	TLSCertFile string // required when TLSPort != 0
	TLSKeyFile  string // required when TLSPort != 0
	// RelayMinPort/RelayMaxPort bound the UDP ports allocated for relayed
	// media. Both 0 (the default) allocates from the OS ephemeral range;
	// setting a range lets the firewall open only those ports. The range width
	// caps the number of concurrent relay allocations.
	RelayMinPort int
	RelayMaxPort int
	// MaxAllocations caps concurrently-live relay allocations node-wide,
	// bounding port-range exhaustion from a single credential. 0 = unlimited.
	MaxAllocations int
	// PlayerAllocPerMinute/PlayerAllocBurst throttle authenticated allocations
	// per player so one credential can't monopolise the global pool. <=0 disables.
	PlayerAllocPerMinute int
	PlayerAllocBurst     int
	// MaxAllocationsPerPlayer caps one player's live allocations on this node.
	// MaxAllocationsPerTenant caps one tenant's live allocations on this node
	// when its credential carries no cap of its own. 0 = unlimited.
	MaxAllocationsPerPlayer int
	MaxAllocationsPerTenant int
	// AllocationMaxBPS caps each allocation's relayed traffic, in bits per
	// second, in each direction. Packets over it are dropped. 0 = unlimited.
	AllocationMaxBPS int64
	// MaxPermissions caps the peer addresses one allocation can have a
	// permission for, and its channels at channelsPerPermission times that.
	// 0 = unlimited.
	MaxPermissions int
	// StreamAuthTimeout is how long a TCP or TLS client has to send its first
	// valid credential. StreamIdleTimeout ends a connection with no traffic
	// from the client after that. 0 uses the defaults, 30 s and 15 min.
	StreamAuthTimeout time.Duration
	StreamIdleTimeout time.Duration
	// StreamWriteTimeout ends a TCP or TLS connection whose client does not read
	// its answers. 0 uses the default, 30 s.
	StreamWriteTimeout time.Duration
	// MaxStreamsPerIP caps the open TCP and TLS connections of one client
	// address on each of the two ports. 0 = unlimited.
	MaxStreamsPerIP int
	// AllowPrivatePeers lets clients relay to loopback/RFC1918/link-local/ULA
	// peer addresses. Default false: the relay refuses to proxy into private
	// space, so a valid credential can't turn the node into an SSRF hop to
	// internal services. Set true only for a self-host relay that legitimately
	// bridges private peers on a trusted network.
	AllowPrivatePeers bool
	// Logger receives the pion server's internal events; nil uses slog.Default.
	Logger *slog.Logger
	Issuer *Issuer
}

// Server wraps pion/turn/v5. One Server per process. It owns every listener it
// opens (UDP packet conns + TCP/TLS listeners); Close releases them all.
type Server struct {
	turn           *pionturn.Server
	conns          []net.PacketConn
	listeners      []net.Listener
	alloc          *allocationLimiter
	playerLimiter  *playerAllocLimiter
	caps           *subjectAllocCaps
	permissions    *permissionRegistry
	streams        map[uint16]*streamListener // key: listener port
	drain          lifecycle.Gate
	publicIP       string
	transports     []string
	certs          *certReloader
	authFailures   atomic.Int64
	allocThrottled atomic.Int64
	peerRejected   atomic.Int64
	bwDropped      atomic.Int64
}

// NewServer binds the configured listeners and starts the underlying pion
// server. The returned Server owns the listeners; callers must invoke Close to
// release the ports.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Issuer == nil {
		return nil, errors.New("relay: issuer is required")
	}
	if cfg.PublicIP == "" {
		return nil, errors.New("relay: public IP is required")
	}
	ip := net.ParseIP(cfg.PublicIP)
	if ip == nil {
		return nil, fmt.Errorf("relay: invalid public IP %q", cfg.PublicIP)
	}
	// The listeners below are hardcoded udp4/tcp4, so an IPv6 public address
	// would either fail to bind or hand clients an unreachable relayed address.
	if ip.To4() == nil {
		return nil, fmt.Errorf("relay: public IP %q must be IPv4; IPv6 listeners are not supported", cfg.PublicIP)
	}
	if (cfg.RelayMinPort == 0) != (cfg.RelayMaxPort == 0) {
		return nil, errors.New("relay: RelayMinPort and RelayMaxPort must be set together")
	}
	bindAddr := cfg.BindAddr
	if bindAddr == "" {
		bindAddr = "0.0.0.0"
	}
	bindPort := cfg.BindPort
	if bindPort == 0 {
		bindPort = 3478
	}

	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	s := &Server{
		publicIP: cfg.PublicIP, transports: []string{"udp"},
		permissions: newPermissionRegistry(), streams: make(map[uint16]*streamListener),
	}
	s.alloc = newAllocationLimiter(relayGenerator(ip, bindAddr, cfg.RelayMinPort, cfg.RelayMaxPort), cfg.MaxAllocations)
	s.playerLimiter = newPlayerAllocLimiter(cfg.PlayerAllocPerMinute, cfg.PlayerAllocBurst)
	s.caps = newSubjectAllocCaps(cfg.MaxAllocationsPerPlayer, cfg.MaxAllocationsPerTenant)

	conn, err := net.ListenPacket("udp4", net.JoinHostPort(bindAddr, strconv.Itoa(bindPort)))
	if err != nil {
		return nil, fmt.Errorf("relay: bind udp %s:%d: %w", bindAddr, bindPort, err)
	}
	s.conns = append(s.conns, conn)
	if cfg.AllowPrivatePeers {
		cfg.Logger.Warn("relay: private peer addresses are allowed; the relay can proxy UDP to loopback/RFC1918/link-local peers")
	}
	relayGen := newPlayerAllocationGenerator(s.alloc, &s.drain, s.playerLimiter, &s.allocThrottled)
	relayGen.caps = s.caps
	relayGen.maxBPS = cfg.AllocationMaxBPS
	relayGen.dropped = &s.bwDropped
	relayGen.permissions = s.permissions
	packetConns := []pionturn.PacketConnConfig{{
		PacketConn:            conn,
		RelayAddressGenerator: relayGen,
		PermissionHandler:     s.limitedPermissionHandler(cfg, conn.LocalAddr()),
	}}

	listenerConfigs, err := s.buildTCPListeners(cfg, bindAddr, relayGen)
	if err != nil {
		_ = s.closeListeners()
		return nil, err
	}

	turnServer, err := pionturn.NewServer(pionturn.ServerConfig{
		Realm:             cfg.Issuer.realm,
		AuthHandler:       s.authHandler(cfg.Issuer),
		QuotaHandler:      s.quotaHandler,
		PacketConnConfigs: packetConns,
		ListenerConfigs:   listenerConfigs,
		LoggerFactory:     newSlogLoggerFactory(cfg.Logger),
		EventHandler:      s.authEventHandler(cfg.Issuer),
	})
	if err != nil {
		_ = s.closeListeners()
		return nil, fmt.Errorf("relay: turn server: %w", err)
	}
	s.turn = turnServer
	if s.certs != nil {
		s.certs.start(certPollInterval)
	}
	return s, nil
}

// relayGenerator picks the pion relay-address generator: a bounded port range
// when both min and max are set (so the firewall can open only that range),
// otherwise the static generator that uses the OS ephemeral range.
func relayGenerator(ip net.IP, bindAddr string, minPort, maxPort int) pionturn.RelayAddressGenerator {
	const maxPortNum = 65535
	if minPort > 0 && minPort <= maxPortNum && maxPort > 0 && maxPort <= maxPortNum {
		return &pionturn.RelayAddressGeneratorPortRange{
			RelayAddress: ip,
			Address:      bindAddr,
			MinPort:      uint16(minPort),
			MaxPort:      uint16(maxPort),
		}
	}
	return &pionturn.RelayAddressGeneratorStatic{RelayAddress: ip, Address: bindAddr}
}

// buildTCPListeners opens the optional TURN/TCP and TURNS/TLS listeners,
// registering each with the shared relay-address generator. Opened listeners
// are tracked on s so a later failure can release them.
func (s *Server) buildTCPListeners(cfg ServerConfig, bindAddr string, relayGen pionturn.RelayAddressGenerator) ([]pionturn.ListenerConfig, error) {
	var configs []pionturn.ListenerConfig
	add := func(ln net.Listener, tlsConfig *tls.Config, transport string) {
		limits := streamLimits{auth: cfg.StreamAuthTimeout, idle: cfg.StreamIdleTimeout, write: cfg.StreamWriteTimeout, perIP: cfg.MaxStreamsPerIP}
		streams := newStreamListener(ln, tlsConfig, limits, cfg.Logger)
		if addr, ok := addrPort(ln.Addr()); ok {
			s.streams[addr.Port()] = streams
		}
		s.listeners = append(s.listeners, streams)
		s.transports = append(s.transports, transport)
		configs = append(configs, pionturn.ListenerConfig{
			Listener: streams, RelayAddressGenerator: relayGen, PermissionHandler: s.limitedPermissionHandler(cfg, ln.Addr())})
	}

	if cfg.TCPPort != 0 {
		ln, err := net.Listen("tcp4", net.JoinHostPort(bindAddr, strconv.Itoa(cfg.TCPPort)))
		if err != nil {
			return nil, fmt.Errorf("relay: bind tcp %s:%d: %w", bindAddr, cfg.TCPPort, err)
		}
		add(ln, nil, "tcp")
	}

	if cfg.TLSPort != 0 {
		certs, err := newCertReloader(cfg.TLSCertFile, cfg.TLSKeyFile, cfg.Logger)
		if err != nil {
			return nil, fmt.Errorf("relay: load tls keypair: %w", err)
		}
		s.certs = certs
		ln, err := net.Listen("tcp4", net.JoinHostPort(bindAddr, strconv.Itoa(cfg.TLSPort)))
		if err != nil {
			return nil, fmt.Errorf("relay: bind tls %s:%d: %w", bindAddr, cfg.TLSPort, err)
		}
		add(ln, &tls.Config{GetCertificate: certs.GetCertificate, MinVersion: tls.VersionTLS12}, "tls")
	}

	return configs, nil
}

// permissionHandler returns the pion PermissionHandler that filters
// CreatePermission/ChannelBind peer addresses. With allowPrivate false (the
// default) it refuses loopback, RFC1918, ULA, link-local, unspecified,
// interface-local, and reservedV4 peers, so a valid relay credential cannot
// proxy UDP into private space. allowPrivate true admits everything (opt-in for trusted
// self-host bridging).
func (s *Server) permissionHandler(allowPrivate bool) pionturn.PermissionHandler {
	return func(_ net.Addr, peerIP net.IP) bool {
		if allowPrivate {
			return true
		}
		if peerIP == nil || isPrivatePeer(peerIP) {
			s.peerRejected.Add(1)
			return false
		}
		return true
	}
}

// limitedPermissionHandler adds the permission limit of an allocation to
// permissionHandler, for the clients of one listener.
func (s *Server) limitedPermissionHandler(cfg ServerConfig, listener net.Addr) pionturn.PermissionHandler {
	allowed := s.permissionHandler(cfg.AllowPrivatePeers)
	return func(client net.Addr, peerIP net.IP) bool {
		return allowed(client, peerIP) && s.permissions.mayPermit(client, listener, peerIP, cfg.MaxPermissions)
	}
}

// reservedV4 lists IPv4 ranges that IsGlobalUnicast and IsPrivate pass but that
// are never public peers. The RFC 6598 carrier-grade NAT range is also the range
// Tailscale assigns from, so a relay node on a tailnet reaches its own operator
// network through it.
var reservedV4 = []net.IPNet{
	{IP: net.IPv4(0, 0, 0, 0), Mask: net.CIDRMask(8, 32)},       // "this network"
	{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)},   // carrier-grade NAT
	{IP: net.IPv4(192, 0, 0, 0), Mask: net.CIDRMask(24, 32)},    // IETF protocol assignments
	{IP: net.IPv4(192, 0, 2, 0), Mask: net.CIDRMask(24, 32)},    // documentation
	{IP: net.IPv4(192, 88, 99, 0), Mask: net.CIDRMask(24, 32)},  // 6to4 relay anycast (deprecated, RFC 7526)
	{IP: net.IPv4(198, 18, 0, 0), Mask: net.CIDRMask(15, 32)},   // benchmarking
	{IP: net.IPv4(198, 51, 100, 0), Mask: net.CIDRMask(24, 32)}, // documentation
	{IP: net.IPv4(203, 0, 113, 0), Mask: net.CIDRMask(24, 32)},  // documentation
	{IP: net.IPv4(240, 0, 0, 0), Mask: net.CIDRMask(4, 32)},     // reserved
}

// isPrivatePeer reports whether peerIP is an address the relay must not proxy
// to when private peers are disallowed.
func isPrivatePeer(peerIP net.IP) bool {
	// IsGlobalUnicast is false for loopback, the unspecified address, IPv4
	// broadcast, every multicast scope, and link-local unicast. It is true for
	// RFC1918, ULA and the reservedV4 ranges, so those are checked below.
	if !peerIP.IsGlobalUnicast() || peerIP.IsPrivate() {
		return true
	}
	return slices.ContainsFunc(reservedV4, func(n net.IPNet) bool { return n.Contains(peerIP) })
}

// Close stops the TURN server and releases every listener.
func (s *Server) Close() error {
	if s.certs != nil {
		s.certs.close()
	}
	var turnErr error
	if s.turn != nil {
		turnErr = s.turn.Close()
	}
	listenerErr := s.closeListeners()
	if turnErr != nil {
		return turnErr
	}
	return listenerErr
}

// closeListeners releases the packet conns and listeners, ignoring the
// already-closed errors pion produces when it has torn a listener down itself.
func (s *Server) closeListeners() error {
	var firstErr error
	for _, c := range s.conns {
		if err := c.Close(); err != nil && !isClosedNetError(err) && firstErr == nil {
			firstErr = err
		}
	}
	for _, l := range s.listeners {
		if err := l.Close(); err != nil && !isClosedNetError(err) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func isClosedNetError(err error) bool {
	return errors.Is(err, net.ErrClosed)
}

// authHandler returns a pion AuthHandler that recomputes the HMAC password for
// the incoming username — selecting the accepted secret by the key id in the
// username — and feeds it through pion's GenerateAuthKey helper. The HMAC
// binding itself is enforced by pion comparing the derived key against the
// client's message-integrity attribute. Every rejection (wrong realm, malformed
// / expired / unknown-kid username) bumps authFailures so credential probing is
// observable on the node.
func (s *Server) authHandler(iss *Issuer) pionturn.AuthHandler {
	return func(attrs *pionturn.RequestAttributes) (string, []byte, bool) {
		if attrs == nil || attrs.Realm != iss.realm {
			s.authFailures.Add(1)
			return "", nil, false
		}
		username := attrs.Username
		// Resolve the HMAC password from the complete expiring username. Pion's
		// user ID is stable across credential renewal so Refresh,
		// CreatePermission, and ChannelBind keep finding the live allocation.
		tenantID, playerID, pw, ok := iss.authForUsername(username, attrs.Method)
		if !ok {
			s.authFailures.Add(1)
			return "", nil, false
		}
		return allocationUserID(tenantID, playerID), pionturn.GenerateAuthKey(username, attrs.Realm, pw), true
	}
}

// authEventHandler counts MESSAGE-INTEGRITY failures. Pion emits OnAuth only
// after AuthHandler resolved a key, so these failures are disjoint from the
// malformed, expired, unknown-key and wrong-realm cases counted above.
//
// On success it records the tenant allocation cap the credential carries. This
// is the first point where pion has verified the HMAC, so a forged username
// cannot change a tenant's cap. AuthHandler runs before that check.
func (s *Server) authEventHandler(iss *Issuer) pionturn.EventHandler {
	handler := pionturn.EventHandler{OnAuth: func(
		client, listener net.Addr,
		_, username, _, _ string,
		verdict bool,
	) {
		if !verdict {
			s.authFailures.Add(1)
			return
		}
		s.streamSignedIn(client, listener)
		if tenantID, expires, allocCap, ok := iss.tenantAllocCap(username); ok {
			s.caps.setTenantCap(tenantID, expires, allocCap)
		}
	}}
	s.permissions.addEvents(&handler)
	return handler
}

func (s *Server) streamSignedIn(client, listener net.Addr) {
	if _, ok := listener.(*net.TCPAddr); !ok {
		return
	}
	if addr, ok := addrPort(listener); ok && s.streams[addr.Port()] != nil {
		s.streams[addr.Port()].signedIn(client)
	}
}

// quotaHandler refuses an Allocate with 486 (Allocation Quota Reached) when the
// player or tenant is already at its cap. It only reads the counts; the
// generator reserves the slot, so concurrent Allocates cannot overshoot.
func (s *Server) quotaHandler(userID, _ string, _ net.Addr) bool {
	tenantID, playerID, ok := parseAllocationUserID(userID)
	if !ok {
		return true // the generator refuses a malformed subject
	}
	return s.caps.check(tenantID, playerID) == nil
}

// ActiveAllocations reports the number of currently-live relay allocations.
func (s *Server) ActiveAllocations() int64 {
	if s.alloc == nil {
		return 0
	}
	return s.alloc.live.Load()
}

// RejectedAllocations reports the cumulative count of allocations refused
// because the node allocation cap was reached.
func (s *Server) RejectedAllocations() int64 {
	if s.alloc == nil {
		return 0
	}
	return s.alloc.rejected.Load()
}

// PlayerCapRejected reports the cumulative count of allocations refused
// because the player was at its live-allocation cap.
func (s *Server) PlayerCapRejected() int64 {
	if s.caps == nil {
		return 0
	}
	return s.caps.playerRejected.Load()
}

// TenantCapRejected reports the cumulative count of allocations refused
// because the tenant was at its live-allocation cap.
func (s *Server) TenantCapRejected() int64 {
	if s.caps == nil {
		return 0
	}
	return s.caps.tenantRejected.Load()
}

// BandwidthDropped reports the cumulative count of relayed packets dropped by
// the per-allocation bandwidth limit, both directions.
func (s *Server) BandwidthDropped() int64 { return s.bwDropped.Load() }

// AuthFailures reports the cumulative count of rejected TURN auth attempts.
func (s *Server) AuthFailures() int64 { return s.authFailures.Load() }

// AllocThrottled reports the cumulative count of authenticated allocations
// refused by the per-player rate limit.
func (s *Server) AllocThrottled() int64 { return s.allocThrottled.Load() }

// PeerRejected reports the cumulative count of CreatePermission/ChannelBind
// attempts refused because the peer address was private and private peers are
// disallowed.
func (s *Server) PeerRejected() int64 { return s.peerRejected.Load() }

// BeginDrain refuses new TURN Allocate requests. Existing allocations keep
// refreshing, binding permissions, and relaying data.
func (s *Server) BeginDrain() { s.drain.BeginDrain() }

// EndDrain accepts new TURN Allocate requests again.
func (s *Server) EndDrain() { s.drain.EndDrain() }

// ActiveWork reports the work a drain waits on: every Allocate admitted
// through the drain gate, from admission until its relayed socket closes.
func (s *Server) ActiveWork() int64 { return s.drain.Entered() }

// RefusedWork reports the cumulative count of Allocate requests refused
// while draining.
func (s *Server) RefusedWork() int64 { return s.drain.RefusedWork() }

// PublicIP reports the address peers reach this relay on.
func (s *Server) PublicIP() string { return s.publicIP }

// Transports lists the client transports this relay listens on: "udp",
// then "tcp" and "tls" when enabled.
func (s *Server) Transports() []string { return append([]string(nil), s.transports...) }
