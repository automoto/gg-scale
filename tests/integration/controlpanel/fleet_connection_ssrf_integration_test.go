//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// tcpCounter is a TCP listener that counts the connections that it accepts
// and closes each one.
type tcpCounter struct {
	ln    net.Listener
	count atomic.Int64
}

func newTCPCounter(t *testing.T, addr string) *tcpCounter {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	c := &tcpCounter{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			c.count.Add(1)
			_ = conn.Close()
		}
	}()
	return c
}

func (c *tcpCounter) port() uint16 {
	return uint16(c.ln.Addr().(*net.TCPAddr).Port) //nolint:gosec // a TCP port fits
}

func (c *tcpCounter) portText() string { return strconv.Itoa(int(c.port())) }

// mapResolver answers the names in the map; each other name does not
// resolve.
type mapResolver map[string][]netip.Addr

func (m mapResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := m[host]; ok {
		return addrs, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// badAddress is a URL that the server must refuse before any plugin call.
type badAddress struct {
	name string
	url  string
}

// badAddresses are the refused URLs. open is a listener on a port in the
// list, closed one on a port that is not in the list, and v6 one on ::1 on a
// port in the list. The allow-list of the server holds 127.0.0.0/8 and the
// link-local and metadata networks.
func badAddresses(open, closed, v6 *tcpCounter) []badAddress {
	o := open.portText()
	return []badAddress{
		{"http URL", "http://127.0.0.1:" + o},
		{"URL with user info", "https://user:pass@127.0.0.1:" + o},
		{"private address", "https://10.20.30.40:" + o},
		{"loopback address outside the allow-list", "https://[::1]:" + v6.portText()},
		{"link-local address in an allowed network", "https://169.254.10.10:" + o},
		{"metadata address in an allowed network", "https://169.254.169.254:" + o},
		{"IPv6 metadata address in an allowed network", "https://[fd00:ec2::254]:" + o},
		{"IPv6 link-local address in an allowed network", "https://[fe80::1]:" + o},
		{"IPv4-mapped IPv6 private address", "https://[::ffff:10.20.30.40]:" + o},
		{"IPv4-mapped IPv6 metadata address", "https://[::ffff:169.254.169.254]:" + o},
		{"port not in the list", "https://127.0.0.1:" + closed.portText()},
		{"name that resolves to a private address", "https://private.ssrf.test:" + o},
		{"name that resolves to loopback outside the allow-list", "https://loopback.ssrf.test:" + v6.portText()},
		{"name that resolves to the metadata address", "https://metadata.ssrf.test:" + o},
		{"name that does not resolve", "https://nowhere.ssrf.test:" + o},
	}
}

var ssrfResolver = mapResolver{
	"private.ssrf.test":  {netip.MustParseAddr("10.20.30.40")},
	"loopback.ssrf.test": {netip.MustParseAddr("::1")},
	"metadata.ssrf.test": {netip.MustParseAddr("169.254.169.254")},
}

// Each server path that takes a URL refuses each bad address next to the URL
// input, before any plugin call, and no listener gets a connection.
func TestConnectionRoutes_should_refuse_each_bad_address_before_a_plugin_call(t *testing.T) {
	// Arrange
	token := "tok-ssrf-stored"
	open, closed, v6 := newTCPCounter(t, "127.0.0.1:0"), newTCPCounter(t, "127.0.0.1:0"), newTCPCounter(t, "[::1]:0")
	w := newAgonesWorld(t, agonesWorldOptions{
		allowed:  []string{"127.0.0.0/8", "169.254.0.0/16", "fd00:ec2::/32", "fe80::/10"},
		ports:    []uint16{open.port(), v6.port()},
		resolver: ssrfResolver, tokens: []string{token},
	})
	owner, csrf := w.owner()
	resp, body := tfPostForm(t, owner, w.connectionsURL(""), w.agonesForm(csrf, "eu", w.cluster.srv.URL, token))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	id := w.connectionID("eu")
	state := func() string {
		return w.text(`SELECT version || ' ' || settings::text || ' ' || credentials::text FROM fleet_connections WHERE id = $1`, id)
	}
	before, calls := state(), w.plugin.tests.Load()
	paths := map[string]func(apiURL string) (string, url.Values){
		"create": func(apiURL string) (string, url.Values) {
			return w.connectionsURL(""), w.agonesForm(csrf, "other", apiURL, token)
		},
		"test of the create form": func(apiURL string) (string, url.Values) {
			return w.connectionsURL("/test"), w.agonesForm(csrf, "other", apiURL, token)
		},
		"change": func(apiURL string) (string, url.Values) {
			f := w.agonesChange(csrf, 1, "eu")
			f.Set("setting_api_url", apiURL)
			f.Set("secret_service_account_token", token)
			return w.connectionsURL("/" + idString(id)), f
		},
		"test of the change form": func(apiURL string) (string, url.Values) {
			f := w.agonesChange(csrf, 1, "eu")
			f.Set("setting_api_url", apiURL)
			f.Set("secret_service_account_token", token)
			return w.connectionsURL("/" + idString(id) + "/test-values"), f
		},
	}

	for _, bad := range badAddresses(open, closed, v6) {
		for name, path := range paths {
			t.Run(name+" with a "+bad.name, func(t *testing.T) {
				target, form := path(bad.url)

				// Act
				resp, body := tfPostForm(t, owner, target, form)

				// Assert
				assert.Equal(t,
					[]any{http.StatusUnprocessableEntity, true, calls},
					[]any{resp.StatusCode, strings.Contains(body, `id="setting_api_url-error">Field api_url: `), w.plugin.tests.Load()})
			})
		}
	}
	t.Run("should_open_no_connection_and_change_nothing", func(t *testing.T) {
		assert.Equal(t,
			[]any{int64(0), int64(0), int64(0), calls, before, int64(1)},
			[]any{open.count.Load(), closed.count.Load(), v6.count.Load(), w.plugin.tests.Load(), state(),
				w.scalar(`SELECT count(*) FROM fleet_connections WHERE deleted_at IS NULL`)})
	})
}

// storedBadWorld is an agonesWorld with one saved connection for each bad
// address. Each row is written to the store with no check, as a row saved
// before the operator made the allow-list or the port list narrower.
type storedBadWorld struct {
	*agonesWorld
	open, closed, v6 *tcpCounter
	stored           []badAddress
	ids              map[string]int64
}

// testsPerMinute is the test budget of the project; 0 is no limit.
func newStoredBadWorld(t *testing.T, testsPerMinute int) storedBadWorld {
	t.Helper()
	open, closed, v6 := newTCPCounter(t, "127.0.0.1:0"), newTCPCounter(t, "127.0.0.1:0"), newTCPCounter(t, "[::1]:0")
	w := newAgonesWorld(t, agonesWorldOptions{ports: []uint16{open.port(), v6.port()}, tokens: []string{"tok-api"}, testsPerMinute: testsPerMinute})
	s := storedBadWorld{agonesWorld: w, open: open, closed: closed, v6: v6, ids: map[string]int64{}}
	s.stored = []badAddress{
		{"http URL", "http://127.0.0.1:" + open.portText()},
		{"URL with user info", "https://user:pass@127.0.0.1:" + open.portText()},
		{"loopback address outside the allow-list", "https://[::1]:" + v6.portText()},
		{"port not in the list", "https://127.0.0.1:" + closed.portText()},
		{"metadata address", "https://169.254.169.254:" + open.portText()},
		{"private address", "https://10.20.30.40:" + open.portText()},
	}
	for i, bad := range s.stored {
		c, err := w.conns.Create(context.Background(), w.tenantA, fleet.ConnectionCreate{
			ProjectID: w.a1, Name: "stored-" + strconv.Itoa(i), Plugin: "agones",
			Settings: map[string]string{"api_url": bad.url, "namespace": "tenant-ns", "ca_certificate": w.cluster.caPEM()},
			Secrets:  fleet.Secrets{"service_account_token": "tok-api"},
		})
		require.NoError(t, err)
		s.ids[bad.name] = c.ID
	}
	return s
}

// connections returns the connections that the three listeners accepted.
func (s storedBadWorld) connections() []int64 {
	return []int64{s.open.count.Load(), s.closed.count.Load(), s.v6.count.Load()}
}

func (s storedBadWorld) health(name string) string {
	return s.text(`SELECT coalesce(health_class, '') FROM fleet_connections WHERE id = $1`, s.ids[name])
}

// A row saved before the allow-list changed (or by any path that missed the
// check) holds a bad address. The test route of the management API must
// refuse it before a plugin call, as the save paths do. Each refused test
// uses one test of the budget; this world has no limit.
func TestConnectionAPITest_should_refuse_a_stored_bad_address_before_a_plugin_call(t *testing.T) {
	// Arrange
	s := newStoredBadWorld(t, 0)
	w, stored, ids := s.agonesWorld, s.stored, s.ids
	w.owner()
	apiToken := w.token(w.ownerID, allScopes...)
	rec := &recorder{}

	for _, bad := range stored {
		t.Run(bad.name, func(t *testing.T) {
			calls := w.plugin.tests.Load()

			// Act
			e := rec.api(t, w, bad.name, apiToken, http.MethodPost, "/v1/project/fleet-connections/"+idString(ids[bad.name])+"/test", "")

			// Assert
			assert.Equal(t, []any{true, calls}, []any{e.status >= http.StatusBadRequest, w.plugin.tests.Load()}, e.body)
		})
	}
	t.Run("should_open_no_connection", func(t *testing.T) {
		assert.Equal(t, []int64{0, 0, 0}, s.connections())
	})
}

// The test of a saved connection on its page refuses a stored bad address
// before a plugin call, and stores the health of a refused address. Each
// refused test uses one test of the budget; this world has no limit.
func TestConnectionPageTest_should_refuse_a_stored_bad_address_before_a_plugin_call(t *testing.T) {
	s := newStoredBadWorld(t, 0)
	owner, csrf := s.owner()

	for _, bad := range s.stored {
		t.Run(bad.name, func(t *testing.T) {
			calls := s.plugin.tests.Load()

			// Act
			resp, body := tfPostForm(t, owner, s.connectionsURL("/"+idString(s.ids[bad.name])+"/test"), url.Values{"_csrf": {csrf}})

			// Assert
			assert.Equal(t,
				[]any{http.StatusUnprocessableEntity, true, calls, "address_refused"},
				[]any{resp.StatusCode, strings.Contains(body, fleet.ErrConnectionAddressRefused.Error()), s.plugin.tests.Load(), s.health(bad.name)})
		})
	}
	assert.Equal(t, []int64{0, 0, 0}, s.connections())
}

// The host takes the test from the budget before it resolves the stored
// address, so a refused stored address uses one test of the budget: the
// next test in the minute is refused with 429.
func TestConnectionPageTest_should_use_one_test_of_the_budget_for_a_stored_bad_address(t *testing.T) {
	// Arrange
	s := newStoredBadWorld(t, 1)
	owner, csrf := s.owner()
	form := url.Values{"_csrf": {csrf}}
	first, _ := tfPostForm(t, owner, s.connectionsURL("/"+idString(s.ids["metadata address"])+"/test"), form)

	// Act
	second, _ := tfPostForm(t, owner, s.connectionsURL("/"+idString(s.ids["private address"])+"/test"), form)

	// Assert
	assert.Equal(t,
		[]int{http.StatusUnprocessableEntity, http.StatusTooManyRequests},
		[]int{first.StatusCode, second.StatusCode})
}

// The health probe of the cleanup job refuses a stored bad address before a
// plugin call, and stores the health of a refused address.
func TestProbeConnection_should_refuse_a_stored_bad_address_before_a_plugin_call(t *testing.T) {
	s := newStoredBadWorld(t, 0)
	admin := s.mgr.ConnectionAdmin()

	for _, bad := range s.stored {
		t.Run(bad.name, func(t *testing.T) {
			calls := s.plugin.tests.Load()

			// Act
			err := admin.ProbeConnection(context.Background(), s.tenantA, s.a1, s.ids[bad.name], 20*time.Second)

			// Assert
			assert.Equal(t,
				[]any{true, calls, "address_refused"},
				[]any{errors.Is(err, fleet.ErrConnectionAddressRefused), s.plugin.tests.Load(), s.health(bad.name)}, err)
		})
	}
	assert.Equal(t, []int64{0, 0, 0}, s.connections())
}

// This test records what a start does today on a connection whose stored
// address the host no longer allows. The host checks no address at a start;
// the Agones plugin refuses the address at connect, and the backend gets no
// connection.
func TestAllocate_records_today_a_start_on_a_stored_address_that_is_no_longer_allowed_with_the_agones_plugin(t *testing.T) {
	// Arrange
	s := newStoredBadWorld(t, 0)
	s.owner()
	apiToken := s.token(s.ownerID, allScopes...)
	s.fleetOn("arena", s.ids["loopback address outside the allow-list"])
	rec := &recorder{}

	// Act
	e := rec.api(t, s.agonesWorld, "allocate", apiToken, http.MethodPost, "/v1/project/allocations", `{"fleet":"arena","region":"eu"}`)

	// Assert
	rows := s.text(`SELECT coalesce(string_agg(status || ' released=' || (released_at IS NOT NULL)::text, ', '), '') FROM game_server_allocations`)
	t.Logf("start on a stored refused address: status %d, body %s, rows %s", e.status, e.body, rows)
	assert.Equal(t,
		[]any{http.StatusBadGateway, true, "failed released=false", []int64{0, 0, 0}},
		[]any{e.status, strings.Contains(e.body, fleet.ErrConnectionAddressRefused.Error()), rows, s.connections()}, e.body)
}

// The save check resolves the name to a public address; at connect time the
// plugin resolves it to 127.0.0.1, which the allow-list does not open. The
// plugin refuses at connect: the listener gets no connection.
func TestCreateConnection_should_refuse_at_connect_a_name_that_moves_to_loopback(t *testing.T) {
	// Arrange
	listener := newTCPCounter(t, "127.0.0.1:0")
	w := newAgonesWorld(t, agonesWorldOptions{
		allowed:  []string{},
		ports:    []uint16{listener.port()},
		resolver: mapResolver{"localhost": {netip.MustParseAddr("8.8.8.8")}},
		tokens:   []string{"tok-rebind"},
	})
	owner, csrf := w.owner()

	// Act
	resp, body := tfPostForm(t, owner, w.connectionsURL(""), w.agonesForm(csrf, "eu", "https://localhost:"+listener.portText(), "tok-rebind"))

	// Assert
	assert.Equal(t,
		[]any{http.StatusUnprocessableEntity, true, int64(1), int64(0), int64(0)},
		[]any{resp.StatusCode, strings.Contains(body, fleet.ErrConnectionAddressRefused.Error()), w.plugin.tests.Load(), listener.count.Load(),
			w.scalar(`SELECT count(*) FROM fleet_connections`)},
		body)
}

// With no session, each connection route sends the browser to the sign-in
// page and calls no plugin.
func TestFleetConnectionRoutes_should_redirect_to_the_sign_in_page_with_no_session(t *testing.T) {
	p := newConnPanel(t, defaultConnOptions())
	c, csrf := p.owner(t)
	id := p.create(t, c, csrf, "eu", "tok-A")
	before, calls := p.connState(t, id), p.plugin.calls()
	anonymous := newBrowser(t)

	for _, rc := range connectionRoutes(id) {
		t.Run(rc.name, func(t *testing.T) {
			// Act
			resp, _ := p.call(t, anonymous, "", p.url(p.tenantA, p.a1, ""), rc)

			// Assert
			assert.Equal(t, []any{http.StatusSeeOther, pathControlPanel + "/login"}, []any{resp.StatusCode, resp.Header.Get("Location")})
		})
	}
	assert.Equal(t, []any{before, calls, 1}, []any{p.connState(t, id), p.plugin.calls(), p.liveConnections(t)})
}
