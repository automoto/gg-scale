package netguard_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/netguard"
)

func prefixes(t *testing.T, raw ...string) []netip.Prefix {
	t.Helper()
	out := make([]netip.Prefix, 0, len(raw))
	for _, r := range raw {
		out = append(out, netip.MustParsePrefix(r))
	}
	return out
}

func TestPolicyCheck_with_no_allow_list(t *testing.T) {
	tests := []struct {
		addr    string
		allowed bool
	}{
		// public
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"2606:4700:4700::1111", true},
		{"::ffff:8.8.8.8", true},
		// private, loopback, CGNAT, "this network"
		{"10.1.2.3", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"127.0.0.1", false},
		{"127.255.255.254", false},
		{"::1", false},
		{"fd12:3456::1", false},
		{"100.64.0.1", false},
		{"0.1.2.3", false},
		// unspecified, broadcast, multicast, link-local
		{"0.0.0.0", false},
		{"::", false},
		{"255.255.255.255", false},
		{"224.0.0.1", false},
		{"ff02::1", false},
		{"169.254.1.1", false},
		{"fe80::1", false},
		// cloud metadata
		{"169.254.169.254", false},
		{"fd00:ec2::254", false},
		{"100.100.100.200", false},
		{"192.0.0.192", false},
		{"168.63.129.16", false},
		// IPv4-mapped forms
		{"::ffff:127.0.0.1", false},
		{"::ffff:10.0.0.1", false},
		{"::ffff:169.254.169.254", false},
		// IPv6 forms that carry an IPv4 address
		{"64:ff9b::7f00:1", false},
		{"64:ff9b::808:808", false},
		{"2002:7f00:1::1", false},
		{"2001:0:4136:e378:8000:63bf:3fff:fdd2", false},
		{"::7f00:1", false},
		// reserved and documentation ranges
		{"192.0.2.1", false},
		{"198.18.0.1", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"240.0.0.1", false},
		{"192.88.99.1", false},
		{"2001:db8::1", false},
		{"100::1", false},
		// IPv6 outside the global unicast range 2000::/3
		{"fec0::1", false},
		{"4000::1", false},
		{"1::1", false},
	}
	p := netguard.Policy{}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			// Act
			err := p.Check(netip.MustParseAddr(tt.addr))

			// Assert
			assert.Equal(t, tt.allowed, err == nil, "err: %v", err)
		})
	}
}

func TestPolicyCheck_should_refuse_an_address_with_a_zone(t *testing.T) {
	err := netguard.Policy{Allowed: prefixes(t, "fd00::/8")}.Check(netip.MustParseAddr("fd00::1%eth0"))

	assert.ErrorIs(t, err, netguard.ErrRefused)
}

// A zone on a global address is refused for its zone. The test checks the
// reason, because the address is also outside the global range check when
// it carries a zone.
func TestPolicyCheck_should_refuse_a_global_address_with_a_zone(t *testing.T) {
	err := netguard.Policy{}.Check(netip.MustParseAddr("2606:4700::1%eth0"))

	assert.ErrorContains(t, err, "zone")
}

// AWS keeps more than one service in fd00:ec2::/32 (metadata, DNS, time),
// so all of it is refused, also inside an allowed network.
func TestPolicyCheck_should_refuse_all_of_the_aws_ipv6_metadata_range(t *testing.T) {
	for _, addr := range []string{"fd00:ec2::254", "fd00:ec2::253", "fd00:ec2::123", "fd00:ec2:ffff::1"} {
		t.Run(addr, func(t *testing.T) {
			err := netguard.Policy{Allowed: prefixes(t, "fd00::/8")}.Check(netip.MustParseAddr(addr))

			assert.ErrorContains(t, err, "metadata")
		})
	}
}

// The local-use NAT64 range and the IPv4-translated range carry an IPv4
// address in their last 32 bits, which is checked as for the other forms.
func TestPolicyCheck_should_check_the_ipv4_address_of_the_other_translated_forms(t *testing.T) {
	tests := []struct {
		name    string
		allowed string
		addr    string
		want    bool
	}{
		{"local_nat64_metadata", "64:ff9b:1::/48", "64:ff9b:1::a9fe:a9fe", false},
		{"local_nat64_private", "64:ff9b:1::/48", "64:ff9b:1::a00:1", false},
		{"local_nat64_loopback", "64:ff9b:1::/48", "64:ff9b:1::7f00:1", false},
		{"local_nat64_public", "64:ff9b:1::/48", "64:ff9b:1::808:808", true},
		{"translated_metadata", "::ffff:0:0:0/96", "::ffff:0:a9fe:a9fe", false},
		{"translated_private", "::ffff:0:0:0/96", "::ffff:0:a00:1", false},
		{"translated_public", "::ffff:0:0:0/96", "::ffff:0:808:808", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := netguard.Policy{Allowed: prefixes(t, tt.allowed)}.Check(netip.MustParseAddr(tt.addr))

			assert.Equal(t, tt.want, err == nil, "err: %v", err)
		})
	}
}

func TestPolicyCheck_should_refuse_the_zero_address_value(t *testing.T) {
	err := netguard.Policy{}.Check(netip.Addr{})

	assert.ErrorIs(t, err, netguard.ErrRefused)
}

func TestPolicyCheck_with_an_allow_list(t *testing.T) {
	tests := []struct {
		name    string
		allowed []string
		addr    string
		want    bool
	}{
		{"private_inside", []string{"10.20.0.0/16"}, "10.20.3.4", true},
		{"private_outside", []string{"10.20.0.0/16"}, "10.21.3.4", false},
		{"mapped_private_inside", []string{"10.20.0.0/16"}, "::ffff:10.20.3.4", true},
		{"loopback_inside", []string{"127.0.0.0/8"}, "127.0.0.1", true},
		{"ula_inside", []string{"fd00:1::/64"}, "fd00:1::5", true},
		{"cgnat_inside", []string{"100.64.0.0/10"}, "100.64.1.1", true},
		{"public_still_allowed", []string{"10.20.0.0/16"}, "8.8.8.8", true},
		// Metadata and link-local stay refused inside an allowed network.
		{"metadata_inside_link_local", []string{"169.254.0.0/16"}, "169.254.169.254", false},
		{"link_local_inside", []string{"169.254.0.0/16"}, "169.254.1.1", false},
		{"metadata_inside_cgnat", []string{"100.64.0.0/10"}, "100.100.100.200", false},
		{"metadata_inside_ula", []string{"fd00::/8"}, "fd00:ec2::254", false},
		{"metadata_inside_everything", []string{"0.0.0.0/0", "::/0"}, "168.63.129.16", false},
		{"multicast_inside_everything", []string{"0.0.0.0/0"}, "224.0.0.1", false},
		{"unspecified_inside_everything", []string{"0.0.0.0/0"}, "0.0.0.0", false},
		{"broadcast_inside_everything", []string{"0.0.0.0/0"}, "255.255.255.255", false},
		// An allowed NAT64 network still refuses a NAT64 address of metadata.
		{"nat64_metadata", []string{"64:ff9b::/96"}, "64:ff9b::a9fe:a9fe", false},
		{"nat64_private_not_allowed", []string{"64:ff9b::/96"}, "64:ff9b::a00:1", false},
		{"nat64_public", []string{"64:ff9b::/96"}, "64:ff9b::808:808", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			p := netguard.Policy{Allowed: prefixes(t, tt.allowed...)}

			// Act
			err := p.Check(netip.MustParseAddr(tt.addr))

			// Assert
			assert.Equal(t, tt.want, err == nil, "err: %v", err)
		})
	}
}

func TestIsMetadata_should_know_the_cloud_metadata_addresses(t *testing.T) {
	for _, addr := range []string{"169.254.169.254", "fd00:ec2::254", "100.100.100.200", "192.0.0.192", "168.63.129.16", "::ffff:169.254.169.254"} {
		assert.True(t, netguard.IsMetadata(netip.MustParseAddr(addr)), addr)
	}
}

func TestCheckURL(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		allowed []string
		want    bool
	}{
		{"public_ip", "https://8.8.8.8:6443", nil, true},
		{"public_ipv6", "https://[2606:4700:4700::1111]/", nil, true},
		{"http", "http://8.8.8.8", nil, false},
		{"other_scheme", "ftp://8.8.8.8", nil, false},
		{"no_scheme", "8.8.8.8:6443", nil, false},
		{"user_info", "https://user:pass@8.8.8.8", nil, false},
		{"user_only", "https://user@8.8.8.8", nil, false},
		{"no_host", "https:///path", nil, false},
		{"opaque", "https:8.8.8.8", nil, false},
		{"private_ip", "https://10.0.0.1:6443", nil, false},
		{"private_ip_allowed", "https://10.0.0.1:6443", []string{"10.0.0.0/8"}, true},
		{"metadata_ip_allowed_network", "https://169.254.169.254", []string{"169.254.0.0/16"}, false},
		{"mapped_loopback", "https://[::ffff:127.0.0.1]/", nil, false},
		{"zone", "https://[fe80::1%25eth0]/", []string{"fe80::/10"}, false},
		{"name_that_resolves_to_loopback", "https://localhost:6443", nil, false},
		{"name_that_resolves_to_loopback_allowed", "https://localhost:6443", []string{"127.0.0.0/8", "::1/128"}, true},
		{"not_a_url", "https://[::1", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			p := netguard.Policy{Allowed: prefixes(t, tt.allowed...)}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// Act
			err := netguard.CheckURL(ctx, tt.raw, p, nil)

			// Assert
			assert.Equal(t, tt.want, err == nil, "err: %v", err)
		})
	}
}

// fakeResolver answers every name with the given addresses.
type fakeResolver []netip.Addr

func (f fakeResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return f, nil
}

func TestCheckURL_should_refuse_a_name_when_one_address_is_refused(t *testing.T) {
	r := fakeResolver{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.1")}

	err := netguard.CheckURL(context.Background(), "https://cluster.example.com", netguard.Policy{}, r)

	assert.ErrorIs(t, err, netguard.ErrRefused)
}

// failingResolver fails each lookup, as a DNS outage does.
type failingResolver struct{}

func (failingResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return nil, errors.New("dns: server misbehaving")
}

// A name that does not resolve is still a refusal at the save, and the
// caller can tell it from a refused address.
func TestCheckURL_should_refuse_a_name_that_does_not_resolve_as_a_failed_lookup(t *testing.T) {
	err := netguard.CheckURL(context.Background(), "https://cluster.example.com", netguard.Policy{}, failingResolver{})

	assert.Equal(t, []bool{true, true}, []bool{errors.Is(err, netguard.ErrRefused), errors.Is(err, netguard.ErrLookupFailed)})
}

func TestCheckURL_should_keep_the_text_of_a_name_that_does_not_resolve(t *testing.T) {
	err := netguard.CheckURL(context.Background(), "https://cluster.example.com", netguard.Policy{}, failingResolver{})

	assert.EqualError(t, err, "netguard: address not allowed: the host name does not resolve")
}

func TestCheckURL_should_refuse_a_refused_address_as_no_failed_lookup(t *testing.T) {
	err := netguard.CheckURL(context.Background(), "https://cluster.example.com", netguard.Policy{}, fakeResolver{netip.MustParseAddr("10.0.0.1")})

	assert.NotErrorIs(t, err, netguard.ErrLookupFailed)
}

func TestCheckURL_should_refuse_a_name_with_no_address(t *testing.T) {
	err := netguard.CheckURL(context.Background(), "https://cluster.example.com", netguard.Policy{}, fakeResolver{})

	assert.ErrorIs(t, err, netguard.ErrRefused)
}

func TestCheckURL_should_accept_a_name_with_public_addresses(t *testing.T) {
	r := fakeResolver{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("2606:4700:4700::1111")}

	err := netguard.CheckURL(context.Background(), "https://cluster.example.com", netguard.Policy{}, r)

	assert.NoError(t, err)
}

func TestControl_should_refuse_an_address_that_is_not_an_ip(t *testing.T) {
	err := netguard.Policy{}.Control("tcp", "cluster.example.com:443", nil)

	assert.ErrorIs(t, err, netguard.ErrRefused)
}

// get dials a test server through a dialer with the policy. The name
// localhost resolves to loopback only when the dialer connects, so the
// check of the resolved address is what refuses it.
func get(t *testing.T, p netguard.Policy, url string) error {
	t.Helper()
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: p.Control}
	client := &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext, Proxy: nil}, Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

func TestControl_should_refuse_a_name_that_resolves_to_loopback_at_connect_time(t *testing.T) {
	// Arrange
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	// Act
	err = get(t, netguard.Policy{}, "http://localhost:"+port)

	// Assert
	assert.ErrorIs(t, err, netguard.ErrRefused)
}

func TestControl_should_connect_to_an_allowed_network(t *testing.T) {
	// Arrange
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(srv.Close)

	// Act
	err := get(t, netguard.Policy{Allowed: prefixes(t, "127.0.0.0/8"), Ports: []uint16{serverPort(t, srv)}}, srv.URL)

	// Assert
	assert.NoError(t, err)
}

func serverPort(t *testing.T, srv *httptest.Server) uint16 {
	t.Helper()
	return uint16(srv.Listener.Addr().(*net.TCPAddr).Port) // #nosec G115 -- a port
}

// The port of an address must be in the list, 443 and 6443 when the policy
// names none, so a connection test cannot probe other ports.
func TestPolicy_should_check_the_port(t *testing.T) {
	cases := map[string]struct {
		ports   []uint16
		control string
		url     string
		wantErr bool
	}{
		"default 443":            {control: "8.8.8.8:443", url: "https://8.8.8.8/api"},
		"default 6443":           {control: "8.8.8.8:6443", url: "https://8.8.8.8:6443"},
		"default refuses 22":     {control: "8.8.8.8:22", url: "https://8.8.8.8:22", wantErr: true},
		"a list allows its port": {ports: []uint16{8443}, control: "8.8.8.8:8443", url: "https://8.8.8.8:8443"},
		"a list refuses 443":     {ports: []uint16{8443}, control: "8.8.8.8:443", url: "https://8.8.8.8", wantErr: true},
		"port 0 refused":         {control: "8.8.8.8:0", url: "https://8.8.8.8:0", wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := netguard.Policy{Ports: tc.ports}

			controlErr := p.Control("tcp", tc.control, nil)
			urlErr := netguard.CheckURL(context.Background(), tc.url, p, nil)

			assert.Equal(t, []bool{tc.wantErr, tc.wantErr}, []bool{errorIsRefused(controlErr), errorIsRefused(urlErr)}, "control %v, url %v", controlErr, urlErr)
		})
	}
}

func errorIsRefused(err error) bool { return errors.Is(err, netguard.ErrRefused) }
