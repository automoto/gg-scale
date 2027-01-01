// Package netguard decides which addresses a connection to a backend that a
// tenant names may reach. The default is public unicast addresses only. An
// operator can allow private networks, but cloud metadata, link-local,
// multicast, unspecified and broadcast addresses are refused always.
//
// Check a URL when it is saved (CheckURL), and check each resolved address
// when a connection opens (Policy.Control as net.Dialer.Control): a name can
// resolve to another address at connect time.
//
// Control sees only the address that is dialed. Through an HTTP proxy that is
// the proxy address, so the proxy can reach any host for the caller. Each
// caller must set http.Transport.Proxy to nil (http.DefaultTransport reads
// HTTPS_PROXY from the environment).
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"syscall"
)

// ErrRefused marks an address or URL that the policy does not allow.
var ErrRefused = errors.New("netguard: address not allowed")

// ErrLookupFailed marks a URL whose host name did not resolve. It is also
// ErrRefused, so a save refuses it, and a caller can tell it from an address
// that the policy refuses.
var ErrLookupFailed = fmt.Errorf("%w: the host name does not resolve", ErrRefused)

// metadataAddrs are cloud instance metadata endpoints. Some are outside the
// link-local range, so an allowed network can hold them; they are refused
// before the allow-list.
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"), // AWS, GCP, Azure, OpenStack and others
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud
	netip.MustParseAddr("192.0.0.192"),     // Oracle Cloud
	netip.MustParseAddr("168.63.129.16"),   // Azure host agent and DNS
}

// awsIPv6Services is the AWS IPv6 range of the instance services: metadata
// (fd00:ec2::254), DNS, time and others. All of it is refused.
var awsIPv6Services = netip.MustParsePrefix("fd00:ec2::/32")

// broadcast is the IPv4 limited broadcast address.
var broadcast = netip.AddrFrom4([4]byte{255, 255, 255, 255})

// globalIPv6 is the IPv6 global unicast range. IsGlobalUnicast passes every
// other IPv6 address that is not loopback, link-local or multicast, for
// example the old site-local fec0::/10, NAT64 64:ff9b::/96 and the
// IPv4-compatible ::/96, so an IPv6 address outside it is refused.
var globalIPv6 = netip.MustParsePrefix("2000::/3")

// reserved are ranges that IsGlobalUnicast passes but that are not public
// destinations. IsPrivate and IsLoopback cover RFC 1918, ULA and loopback.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("192.88.99.0/24"),  // 6to4 relay anycast
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved
	netip.MustParsePrefix("2001::/32"),       // Teredo: reaches an IPv4 address
	netip.MustParsePrefix("2001:2::/48"),     // benchmarking
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("2002::/16"),       // 6to4: reaches an IPv4 address
	netip.MustParsePrefix("3fff::/20"),       // documentation
}

// IsMetadata reports whether addr is a cloud metadata address, also in its
// IPv4-mapped IPv6 form.
func IsMetadata(addr netip.Addr) bool {
	addr = addr.Unmap()
	return slices.Contains(metadataAddrs, addr) || awsIPv6Services.Contains(addr)
}

// Policy is the address rule of one kind of connection. Allowed are private
// networks that the operator opens (FLEET_CONNECTION_ALLOWED_CIDRS).
type Policy struct {
	Allowed []netip.Prefix
	// Ports are the ports that an address may name
	// (FLEET_CONNECTION_ALLOWED_PORTS). With none, 443 and 6443.
	Ports []uint16
}

// Check returns an error that wraps ErrRefused when the policy does not
// allow addr. The order: refuse an address with a zone; refuse metadata,
// link-local, multicast, unspecified and broadcast addresses always; allow
// an address in Allowed; refuse private, loopback and reserved addresses;
// allow a global unicast address. An IPv6 address that carries an IPv4
// address (NAT64, 6to4, IPv4-compatible) is allowed only when the IPv4
// address is allowed too.
func (p Policy) Check(addr netip.Addr) error {
	if err := p.check(addr); err != nil {
		return err
	}
	if v4, ok := embeddedIPv4(addr.Unmap()); ok {
		return p.check(v4)
	}
	return nil
}

func (p Policy) check(addr netip.Addr) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: no address", ErrRefused)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("%w: an address with a zone", ErrRefused)
	}
	addr = addr.Unmap()
	if reason := alwaysRefused(addr); reason != "" {
		return fmt.Errorf("%w: %s", ErrRefused, reason)
	}
	if slices.ContainsFunc(p.Allowed, func(n netip.Prefix) bool { return n.Contains(addr) }) {
		return nil
	}
	switch {
	case addr.IsLoopback():
		return fmt.Errorf("%w: a loopback address", ErrRefused)
	case addr.IsPrivate():
		return fmt.Errorf("%w: a private address", ErrRefused)
	case slices.ContainsFunc(reserved, func(n netip.Prefix) bool { return n.Contains(addr) }):
		return fmt.Errorf("%w: a reserved address", ErrRefused)
	case addr.Is6() && !globalIPv6.Contains(addr):
		return fmt.Errorf("%w: not a global IPv6 address", ErrRefused)
	case !addr.IsGlobalUnicast():
		return fmt.Errorf("%w: not a unicast address", ErrRefused)
	}
	return nil
}

// alwaysRefused names the class of an address that no allow-list opens, or
// returns "".
func alwaysRefused(addr netip.Addr) string {
	switch {
	case IsMetadata(addr):
		return "a cloud metadata address"
	case addr.IsLinkLocalUnicast():
		return "a link-local address"
	case addr.IsMulticast():
		return "a multicast address"
	case addr.IsUnspecified():
		return "the unspecified address"
	case addr == broadcast:
		return "the broadcast address"
	}
	return ""
}

var (
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	localNAT64 = netip.MustParsePrefix("64:ff9b:1::/48")
	translated = netip.MustParsePrefix("::ffff:0:0:0/96")
	sixToFour  = netip.MustParsePrefix("2002::/16")
	compatible = netip.MustParsePrefix("::/96")
)

// embeddedIPv4 returns the IPv4 address that a NAT64 (also the local-use
// 64:ff9b:1::/48, read at its /96 place), IPv4-translated, 6to4 or
// IPv4-compatible IPv6 address carries. :: and ::1 are in the
// IPv4-compatible range but carry no IPv4 address (0.0.0.0/8 is not one).
func embeddedIPv4(addr netip.Addr) (netip.Addr, bool) {
	if !addr.Is6() {
		return netip.Addr{}, false
	}
	b := addr.As16()
	switch {
	case nat64.Contains(addr), localNAT64.Contains(addr), translated.Contains(addr), compatible.Contains(addr) && b[12] != 0:
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	case sixToFour.Contains(addr):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	}
	return netip.Addr{}, false
}

// defaultPorts are the ports of a policy that names none: HTTPS and the
// Kubernetes API.
var defaultPorts = []uint16{443, 6443}

// CheckPort returns an error that wraps ErrRefused when the policy does not
// allow port.
func (p Policy) CheckPort(port string) error {
	ports := p.Ports
	if len(ports) == 0 {
		ports = defaultPorts
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || !slices.Contains(ports, uint16(n)) {
		return fmt.Errorf("%w: the port is not allowed (FLEET_CONNECTION_ALLOWED_PORTS)", ErrRefused)
	}
	return nil
}

// Control is a net.Dialer.Control function. It runs for each connection
// after the name is resolved, so it checks the address and the port that
// are dialed.
func (p Policy) Control(_, address string, _ syscall.RawConn) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: the dialed address is not an IP address", ErrRefused)
	}
	if err := p.CheckPort(port); err != nil {
		return err
	}
	return p.Check(addr)
}

// Resolver resolves a name to its addresses. *net.Resolver is one.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// CheckURL checks the URL of a backend when it is saved: https only, no user
// part, a host. An IP address is checked; a name is resolved with r
// (net.DefaultResolver when nil) and each of its addresses is checked. A
// name that does not resolve is ErrLookupFailed. A name with no address, or
// with one address that the policy refuses, is refused. The error names the
// class of the address, not the address.
func CheckURL(ctx context.Context, raw string, p Policy, r Resolver) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: not a URL", ErrRefused)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%w: the URL must start with https://", ErrRefused)
	}
	if u.User != nil {
		return fmt.Errorf("%w: the URL must not have a user name or password", ErrRefused)
	}
	host := u.Hostname()
	if u.Opaque != "" || host == "" {
		return fmt.Errorf("%w: the URL has no host", ErrRefused)
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	if err := p.CheckPort(port); err != nil {
		return err
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return p.Check(addr)
	}
	if r == nil {
		r = net.DefaultResolver
	}
	addrs, err := r.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return ErrLookupFailed
	}
	if len(addrs) == 0 {
		return fmt.Errorf("%w: the host name has no address", ErrRefused)
	}
	for _, addr := range addrs {
		if err := p.Check(addr); err != nil {
			return fmt.Errorf("the host name resolves to an address that is not allowed: %w", err)
		}
	}
	return nil
}
