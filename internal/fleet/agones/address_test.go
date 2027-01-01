package agones_test

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// withURL returns conn with another api_url.
func withURL(conn *fleet.Connection, raw string) *fleet.Connection {
	conn.Settings["api_url"] = raw
	return conn
}

// hostPort returns the port part of the fake cluster URL.
func portOf(c *cluster) string {
	u, _ := url.Parse(c.srv.URL)
	return u.Port()
}

func TestConnection_should_refuse_an_address_outside_the_host_allow_list_before_it_connects(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	conn := connTo(c, 9, 1, tenantToken, "tenant-ns")
	conn.AllowedCIDRs = nil

	err := be.HealthCheck(t.Context(), conn)

	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 0}, []any{classOf(err), c.connCount()})
}

// The port list comes from the host (FLEET_CONNECTION_ALLOWED_PORTS): an
// address on another port is refused before the plugin connects.
func TestConnection_should_refuse_a_port_outside_the_host_port_list_before_it_connects(t *testing.T) {
	// Each list is built from the free port of the cluster of the case, and
	// never holds it.
	cases := map[string]func(port uint16) []uint16{
		"another port":         func(port uint16) []uint16 { return []uint16{otherPort(port)} },
		"no list, the default": func(uint16) []uint16 { return nil },
	}
	for name, ports := range cases {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			be, _ := connBackend(t)
			conn := connTo(c, 9, 1, tenantToken, "tenant-ns")
			conn.AllowedPorts = ports(portNumberOf(c))

			err := be.HealthCheck(t.Context(), conn)

			assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 0}, []any{classOf(err), c.connCount()})
		})
	}
}

// otherPort returns a port that is not port.
func otherPort(port uint16) uint16 {
	if port == 65535 {
		return port - 1
	}
	return port + 1
}

func TestConnection_should_not_take_the_allow_list_from_the_settings(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	conn := connTo(c, 9, 1, tenantToken, "tenant-ns")
	conn.AllowedCIDRs = nil
	conn.Settings["allowed_cidrs"] = "127.0.0.0/8"
	conn.Settings["allowed_cidr"] = "127.0.0.0/8"

	err := be.HealthCheck(t.Context(), conn)

	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 0}, []any{classOf(err), c.connCount()})
}

// loopbackListener counts the connections that it accepts and closes each.
type loopbackListener struct {
	l        net.Listener
	mu       sync.Mutex
	accepted int
}

func newLoopbackListener(t *testing.T) *loopbackListener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	ll := &loopbackListener{l: l}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			ll.mu.Lock()
			ll.accepted++
			ll.mu.Unlock()
			_ = c.Close()
		}
	}()
	return ll
}

func (ll *loopbackListener) addr() string { return ll.l.Addr().String() }

func (ll *loopbackListener) count() int {
	ll.mu.Lock()
	defer ll.mu.Unlock()
	return ll.accepted
}

// A metadata address is refused also when the host opens its network. The
// backend dials only a loopback listener of the test, so a broken check
// sends no packet to the real address.
func TestConnection_should_refuse_a_metadata_address_also_when_its_network_is_allowed(t *testing.T) {
	ll := newLoopbackListener(t)
	be, _ := connBackend(t)
	be.DialOnlyTo(ll.addr())
	conn := withURL(connTo(newCluster(t), 9, 1, tenantToken, "tenant-ns"), "https://169.254.169.254")
	conn.AllowedCIDRs = []string{"169.254.0.0/16"}

	err := be.HealthCheck(t.Context(), conn)

	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 0}, []any{classOf(err), ll.count()})
}

// The check is on the address that a name resolves to when it connects, not
// on the name.
func TestConnection_should_refuse_a_name_that_resolves_to_a_refused_address(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	conn := withURL(connTo(c, 9, 1, tenantToken, "tenant-ns"), "https://localhost:"+portOf(c))
	conn.AllowedCIDRs = nil

	err := be.HealthCheck(t.Context(), conn)

	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 0}, []any{classOf(err), c.connCount()})
}

func TestConnection_should_refuse_a_private_address(t *testing.T) {
	ll := newLoopbackListener(t)
	be, _ := connBackend(t)
	be.DialOnlyTo(ll.addr())
	conn := withURL(connTo(newCluster(t), 9, 1, tenantToken, "tenant-ns"), "https://10.255.255.1:6443")
	conn.AllowedCIDRs = nil

	err := be.HealthCheck(t.Context(), conn)

	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 0}, []any{classOf(err), ll.count()})
}

// Outside the allow-list a tenant must not learn whether an internal name
// exists. A name under .invalid never resolves; the error is the same as
// the error of a refused address.
func TestConnection_should_refuse_a_name_that_does_not_resolve_as_a_refused_address(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	refused := connTo(c, 8, 1, tenantToken, "tenant-ns")
	refused.AllowedCIDRs = nil
	refusedErr := be.HealthCheck(t.Context(), refused)
	require.Error(t, refusedErr)
	missing := withURL(connTo(c, 9, 1, tenantToken, "tenant-ns"), "https://no-such-cluster.invalid:6443")
	missing.AllowedCIDRs = nil

	err := be.HealthCheck(t.Context(), missing)

	assert.EqualError(t, err, refusedErr.Error())
}

// A redirect to the same host is refused too: no other-host check is in
// play, so only the redirect checks refuse it.
func TestConnection_should_refuse_a_redirect_to_the_same_host(t *testing.T) {
	var mu sync.Mutex
	moved := 0
	c := clusterOf(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/moved/") {
			http.Redirect(w, r, "/moved"+r.URL.Path, http.StatusFound)
			return
		}
		mu.Lock()
		moved++
		mu.Unlock()
		writeJSON(w, map[string]string{"major": "1", "minor": "30"})
	})
	be, _ := connBackend(t)

	err := be.HealthCheck(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 0}, []any{classOf(err), moved})
}

// A redirect is not followed, also to a server that the allow-list opens:
// the token would go with it.
func TestConnection_should_not_follow_a_redirect(t *testing.T) {
	target := newCluster(t)
	c := newCluster(t)
	c.set(func(c *cluster) { c.redirect = target.srv.URL })
	be, _ := connBackend(t)
	conn := connTo(c, 9, 1, tenantToken, "tenant-ns")

	err := be.HealthCheck(t.Context(), conn)

	assert.Equal(t, []any{fleet.ErrConnectionAddressRefused, 0, 1}, []any{classOf(err), target.connCount(), len(c.snapshot())})
}

func TestConnection_should_refuse_a_url_that_is_not_https_with_a_host(t *testing.T) {
	c := newCluster(t)
	cases := map[string]string{
		"should_refuse_http":          strings.Replace(c.srv.URL, "https://", "http://", 1),
		"should_refuse_user_info":     strings.Replace(c.srv.URL, "https://", "https://user:pw@", 1),
		"should_refuse_no_host":       "https://",
		"should_refuse_an_empty_url":  "",
		"should_refuse_a_query":       c.srv.URL + "?a=b",
		"should_refuse_no_url_at_all": "::not a url",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			be, _ := connBackend(t)

			err := be.HealthCheck(t.Context(), withURL(connTo(c, 9, 1, tenantToken, "tenant-ns"), raw))

			assert.Equal(t, fleet.ErrConnectionAddressRefused, classOf(err))
		})
	}
	assert.Zero(t, c.connCount())
}

func TestConnection_should_check_tls_with_the_ca_of_the_connection_only(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	conn := connTo(c, 9, 1, tenantToken, "tenant-ns")
	conn.Settings["ca_certificate"] = otherCA(t)

	err := be.HealthCheck(t.Context(), conn)

	assert.Equal(t, []any{fleet.ErrConnectionTLS, 0}, []any{classOf(err), len(c.snapshot())})
}

func TestConnection_should_refuse_a_ca_certificate_that_does_not_parse(t *testing.T) {
	cases := map[string]string{
		"should_refuse_an_empty_ca": "",
		"should_refuse_text":        "not a certificate",
		"should_refuse_a_bad_block": "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n",
	}
	for name, ca := range cases {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			be, _ := connBackend(t)
			conn := connTo(c, 9, 1, tenantToken, "tenant-ns")
			conn.Settings["ca_certificate"] = ca

			err := be.HealthCheck(t.Context(), conn)

			assert.Equal(t, []any{fleet.ErrConnectionTLS, 0}, []any{classOf(err), c.connCount()})
		})
	}
}

func TestConnection_should_refuse_a_namespace_that_is_not_a_dns_label(t *testing.T) {
	for _, ns := range []string{"", "Tenant", "a/b", "../x", strings.Repeat("a", 64)} {
		t.Run(ns, func(t *testing.T) {
			c := newCluster(t)
			be, _ := connBackend(t)

			err := be.HealthCheck(t.Context(), connTo(c, 9, 1, tenantToken, ns))

			assert.Equal(t, []any{fleet.ErrConnectionPlugin, 0}, []any{classOf(err), c.connCount()})
		})
	}
}

func TestConnection_should_refuse_a_missing_or_malformed_token(t *testing.T) {
	for name, token := range map[string]string{"should_refuse_no_token": "", "should_refuse_a_line_break": "tok\r\nX-Other: 1"} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			be, _ := connBackend(t)

			err := be.HealthCheck(t.Context(), connTo(c, 9, 1, token, "tenant-ns"))

			assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionCredentials), c.connCount()})
		})
	}
}

func TestConnection_should_refuse_an_allow_list_entry_that_does_not_parse(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	conn := connTo(c, 9, 1, tenantToken, "tenant-ns")
	conn.AllowedCIDRs = []string{"127.0.0.0/8", "not a network"}

	err := be.HealthCheck(t.Context(), conn)

	assert.Equal(t, []any{fleet.ErrConnectionPlugin, 0}, []any{classOf(err), c.connCount()})
}

// A cluster can answer with a body without end; the plugin reads at most a
// fixed number of bytes of it.
func TestConnection_should_stop_reading_an_answer_that_is_too_long(t *testing.T) {
	big := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"`))
		chunk := []byte(strings.Repeat("a", 65536))
		for range 1024 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	big.StartTLS()
	t.Cleanup(big.Close)
	c := &cluster{srv: big}
	be, _ := connBackend(t)

	err := be.HealthCheck(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"))

	assert.Equal(t, fleet.ErrConnectionPlugin, classOf(err))
}
