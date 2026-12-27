//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/lifecycle"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/relay"
	"github.com/automoto/gg-scale/internal/relaymeter"
	"github.com/automoto/gg-scale/internal/relaynode"
	"github.com/automoto/gg-scale/internal/tenant"
)

const (
	relayNodesAdminToken = "platform-admin-token-0123456789abcdef"
	relayNodesProbeToken = "relay-lifecycle-token-0123456789abcdef"
	relayNodesSecret     = "relay-nodes-shared-secret-0123456789abcdef"
)

// relayNodesFixture is an API server with the relay node registry, plus a
// monitor that probes the registry on demand instead of every 10s.
type relayNodesFixture struct {
	c       *cluster
	srv     *httptest.Server
	store   *relaynode.Store
	monitor *relaynode.Monitor
	issuer  *relay.Issuer
	apiKey  string
	access  string
}

func newRelayNodesFixture(t *testing.T, name string, opts ...func(*httpapi.Deps)) *relayNodesFixture {
	t.Helper()
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, name)
	_, err := c.bootstrapPool.Exec(t.Context(),
		`UPDATE api_keys SET key_type = 'publishable', scopes = ARRAY['p2p_relay']::text[]
		  WHERE tenant_id = $1 AND project_id = $2`,
		tenantID, projectID)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(t.Context(),
		`INSERT INTO feature_grants (tenant_id, project_id, feature, enabled, reason)
		 VALUES ($1, $2, $3, true, 'integration test fixture')`,
		tenantID, projectID, string(rbac.FeatureP2PRelay))
	require.NoError(t, err)

	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	pool := db.NewPool(c.appPool)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	store := relaynode.NewStore(pool)
	issuer := relay.NewIssuer(relayNodesSecret, "relay.test", time.Minute)
	deps := httpapi.Deps{
		Version:            "v1",
		Commit:             "test",
		Pool:               pool,
		Lookup:             tenant.NewSQLLookup(c.appPool),
		Limiter:            ratelimit.NewCacheLimiter(c.cache),
		Signer:             signer,
		Cache:              c.cache,
		RBAC:               authorizer,
		RelayIssuer:        issuer,
		RelayNodes:         relaynode.NewSelector(store.Eligible, nil),
		RelayNodeAdmin:     store,
		PlatformAdminToken: relayNodesAdminToken,
	}
	for _, opt := range opts {
		opt(&deps)
	}
	srv := httptest.NewServer(httpapi.NewRouter(deps))
	t.Cleanup(srv.Close)
	return &relayNodesFixture{
		c:       c,
		srv:     srv,
		store:   store,
		monitor: relaynode.NewMonitor(store, relaynode.NewProber(relayNodesProbeToken, 200*time.Millisecond), slog.New(slog.DiscardHandler)),
		issuer:  issuer,
		apiKey:  name,
		access:  anonymousLogin(t, srv.URL, name),
	}
}

// register adds a node through the admin API and returns its id.
func (f *relayNodesFixture) register(t *testing.T, region, lifecycleURL string, turnURLs ...string) int64 {
	t.Helper()
	body, err := json.Marshal(map[string]any{"region": region, "turn_urls": turnURLs, "lifecycle_url": lifecycleURL})
	require.NoError(t, err)
	resp, out := f.admin(t, http.MethodPost, "/v1/admin/relay-nodes", string(body))
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(out))
	var n relaynode.Node
	require.NoError(t, json.Unmarshal(out, &n))
	return n.ID
}

func (f *relayNodesFixture) admin(t *testing.T, method, path, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+relayNodesAdminToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, out
}

func (f *relayNodesFixture) probe(t *testing.T) {
	t.Helper()
	require.NoError(t, f.monitor.ProbeAll(t.Context()))
}

// credentials requests relay credentials, optionally for a region.
func (f *relayNodesFixture) credentials(t *testing.T, region string) (int, relay.Credentials) {
	t.Helper()
	path := "/v1/relay/credentials"
	if region != "" {
		path += "?region=" + region
	}
	return f.credentialsAt(t, path)
}

func (f *relayNodesFixture) credentialsAt(t *testing.T, path string) (int, relay.Credentials) {
	t.Helper()
	resp, body := authedReq(t, http.MethodPost, f.srv.URL+path, f.apiKey, f.access, nil)
	var creds relay.Credentials
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(body, &creds))
	}
	return resp.StatusCode, creds
}

// fakeLifecycle serves a fixed GET /lifecycle document whose state can change.
type fakeLifecycle struct {
	srv   *httptest.Server
	state atomic.Value
	code  atomic.Int64
}

func newFakeLifecycle(t *testing.T, state string) *fakeLifecycle {
	t.Helper()
	f := &fakeLifecycle{}
	f.state.Store(state)
	f.code.Store(http.StatusOK)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(f.code.Load()))
		_, _ = fmt.Fprintf(w, `{"role":"relay","state":%q,"active_work":0,"details":{}}`, f.state.Load())
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLifecycle) url() string { return f.srv.URL + "/lifecycle" }

// startLifecycleRelay boots a real TURN relay on loopback with its lifecycle
// routes, the way `ggscale-server relay` serves them on RELAY_HEALTH_ADDR.
func startLifecycleRelay(t *testing.T, issuer *relay.Issuer) (turnURL string, lc *lifecycle.Controller, lifecycleURL string) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := conn.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, conn.Close())
	srv, err := relay.NewServer(relay.ServerConfig{
		PublicIP: "127.0.0.1",
		BindAddr: "127.0.0.1",
		BindPort: port,
		Issuer:   issuer,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	lc = lifecycle.New(lifecycle.Config{Role: "relay", Commit: "test", Token: relayNodesProbeToken, Work: srv})
	mux := http.NewServeMux()
	lc.Mount(mux)
	health := httptest.NewServer(mux)
	t.Cleanup(health.Close)
	lc.MarkReady()
	return "turn:" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "?transport=udp", lc, health.URL + "/lifecycle"
}

// allocateThrough dials the TURN URL from a credential set and allocates.
func allocateThrough(t *testing.T, creds relay.Credentials) error {
	t.Helper()
	require.NotEmpty(t, creds.URLs)
	addr := strings.TrimSuffix(strings.TrimPrefix(creds.URLs[0], "turn:"), "?transport=udp")
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client, err := turn.NewClient(&turn.ClientConfig{
		TURNServerAddr: addr,
		Conn:           conn,
		Username:       creds.Username,
		Password:       creds.Password,
		Realm:          creds.Realm,
		LoggerFactory:  logging.NewDefaultLoggerFactory(),
	})
	require.NoError(t, err)
	t.Cleanup(client.Close)
	require.NoError(t, client.Listen())
	relayConn, err := client.Allocate()
	if err != nil {
		return err
	}
	return relayConn.Close()
}

func TestRelayNodes_should_allocate_through_a_node_registered_by_the_admin_api(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-e2e")
	turnURL, _, lifecycleURL := startLifecycleRelay(t, f.issuer)
	f.register(t, "us-east", lifecycleURL, turnURL)
	f.probe(t)

	code, creds := f.credentials(t, "us-east")
	require.Equal(t, http.StatusOK, code)

	assert.NoError(t, allocateThrough(t, creds))
}

func TestRelayNodes_should_issue_a_plan_capped_credential_the_relay_accepts(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-plan-cap", func(d *httpapi.Deps) {
		d.RelayIssuer.SetTenantCapInCredentials(true)
		d.RelayMeter = relaymeter.New(d.Pool, nil, "")
	})
	_, err := f.c.bootstrapPool.Exec(t.Context(),
		`UPDATE tenants SET enforce_quotas = true WHERE name = $1`, "tenant-relay-nodes-plan-cap")
	require.NoError(t, err)
	turnURL, _, lifecycleURL := startLifecycleRelay(t, f.issuer)
	f.register(t, "us-east", lifecycleURL, turnURL)
	f.probe(t)

	code, creds := f.credentials(t, "us-east")
	require.Equal(t, http.StatusOK, code)
	require.True(t, strings.HasSuffix(creds.Username, ":200"), "tier_0 cap in %q", creds.Username)

	assert.NoError(t, allocateThrough(t, creds))
}

func TestRelayNodes_should_list_the_node_and_its_region_in_credentials(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-region")
	turnURL, _, lifecycleURL := startLifecycleRelay(t, f.issuer)
	f.register(t, "us-east", lifecycleURL, turnURL)
	f.probe(t)

	_, creds := f.credentials(t, "us-east")

	assert.Equal(t, []any{[]string{turnURL}, "us-east"}, []any{creds.URLs, creds.Region})
}

func TestRelayNodes_should_return_503_with_no_eligible_node(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-none")

	code, _ := f.credentials(t, "")

	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestRelayNodes_should_not_advertise_a_node_before_its_first_probe(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-unprobed")
	lc := newFakeLifecycle(t, "active")
	f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")

	code, _ := f.credentials(t, "us-east")

	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestRelayNodes_should_stop_advertising_a_draining_node_on_the_next_probe(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-drain")
	_, relayLC, lifecycleURL := startLifecycleRelay(t, f.issuer)
	f.register(t, "us-east", lifecycleURL, "turn:a.example.com:3478")
	f.probe(t)
	relayLC.Drain()

	f.probe(t)

	code, _ := f.credentials(t, "us-east")
	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestRelayNodes_should_advertise_a_resumed_node_again(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-resume")
	_, relayLC, lifecycleURL := startLifecycleRelay(t, f.issuer)
	f.register(t, "us-east", lifecycleURL, "turn:a.example.com:3478")
	relayLC.Drain()
	f.probe(t)
	relayLC.Resume()

	f.probe(t)

	code, _ := f.credentials(t, "us-east")
	assert.Equal(t, http.StatusOK, code)
}

func TestRelayNodes_should_stop_advertising_a_node_whose_lifecycle_url_times_out(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-timeout")
	lc := newFakeLifecycle(t, "active")
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		lc.srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		close(release)
		slow.Close()
	})
	f.register(t, "us-east", slow.URL+"/lifecycle", "turn:a.example.com:3478")

	f.probe(t)

	code, _ := f.credentials(t, "us-east")
	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestRelayNodes_should_mark_a_node_unhealthy_on_401(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-401")
	lc := newFakeLifecycle(t, "active")
	lc.code.Store(http.StatusUnauthorized)
	id := f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")

	f.probe(t)

	nodes, err := f.store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.NotNil(t, nodes[0].LastProbeError)
	assert.Equal(t, []any{id, false, relaynode.FailureUnauthorized}, []any{nodes[0].ID, nodes[0].LastProbeOK, *nodes[0].LastProbeError})
}

func TestRelayNodes_should_clear_the_probe_error_after_a_good_probe(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-recover")
	lc := newFakeLifecycle(t, "active")
	lc.code.Store(http.StatusServiceUnavailable)
	f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")
	f.probe(t)
	lc.code.Store(http.StatusOK)

	f.probe(t)

	nodes, err := f.store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Nil(t, nodes[0].LastProbeError)
}

func TestRelayNodes_should_report_a_stale_node_as_ineligible_in_the_admin_list(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-stale-list")
	id := f.register(t, "us-east", newFakeLifecycle(t, "active").url(), "turn:a.example.com:3478")
	f.probe(t)
	_, err := f.c.bootstrapPool.Exec(context.Background(),
		`UPDATE relay_nodes SET last_probe_at = now() - interval '31 seconds' WHERE id = $1`, id)
	require.NoError(t, err)

	nodes, err := f.store.List(t.Context())

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.False(t, nodes[0].Eligible)
}

func TestRelayNodes_should_stop_advertising_a_node_whose_last_probe_is_stale(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-stale")
	lc := newFakeLifecycle(t, "active")
	id := f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")
	f.probe(t)
	_, err := f.c.bootstrapPool.Exec(context.Background(),
		`UPDATE relay_nodes SET last_probe_at = now() - interval '31 seconds' WHERE id = $1`, id)
	require.NoError(t, err)

	code, _ := f.credentials(t, "us-east")

	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestRelayNodes_should_serve_the_same_node_to_the_same_player(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-sticky")
	for _, host := range []string{"a", "b", "c"} {
		f.register(t, "us-east", newFakeLifecycle(t, "active").url(), "turn:"+host+".example.com:3478")
	}
	f.probe(t)
	_, first := f.credentials(t, "us-east")
	require.Len(t, first.URLs, 1)

	for range 3 {
		code, creds := f.credentials(t, "us-east")
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, first.URLs, creds.URLs)
	}
}

func TestRelayNodes_should_never_advertise_or_probe_a_retired_node(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-retire")
	lc := newFakeLifecycle(t, "active")
	id := f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")
	resp, body := f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	f.probe(t)

	nodes, err := f.store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Nil(t, nodes[0].LastProbeAt)
}

func TestRelayNodes_should_allow_reregistering_a_retired_lifecycle_url(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-rereg")
	lc := newFakeLifecycle(t, "active")
	id := f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")
	f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")

	second := f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")

	assert.NotEqual(t, id, second)
}

func TestRelayNodes_should_refuse_a_duplicate_known_lifecycle_url(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-dup")
	lc := newFakeLifecycle(t, "active")
	f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")
	body := fmt.Sprintf(`{"region":"us-east","turn_urls":["turn:b.example.com:3478"],"lifecycle_url":%q}`, lc.url())

	resp, _ := f.admin(t, http.MethodPost, "/v1/admin/relay-nodes", body)

	assert.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestRelayNodes_should_report_eligibility_in_the_admin_list(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-list")
	f.register(t, "us-east", newFakeLifecycle(t, "active").url(), "turn:a.example.com:3478")
	f.probe(t)

	resp, body := f.admin(t, http.MethodGet, "/v1/admin/relay-nodes", "")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Nodes []relaynode.Node `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	require.Len(t, out.Nodes, 1)
	assert.True(t, out.Nodes[0].Eligible)
}

func (f *relayNodesFixture) registerBody(t *testing.T, body string) relaynode.Node {
	t.Helper()
	resp, out := f.admin(t, http.MethodPost, "/v1/admin/relay-nodes", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(out))
	var n relaynode.Node
	require.NoError(t, json.Unmarshal(out, &n))
	return n
}

func TestRelayNodes_should_register_with_weight_100_when_omitted(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-weight-default")
	body := fmt.Sprintf(`{"region":"us-east","turn_urls":["turn:a.example.com:3478"],"lifecycle_url":%q}`, newFakeLifecycle(t, "active").url())

	n := f.registerBody(t, body)

	assert.Equal(t, 100, n.Weight)
}

func TestRelayNodes_should_register_with_the_given_weight(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-weight-given")
	body := fmt.Sprintf(`{"region":"us-east","turn_urls":["turn:a.example.com:3478"],"lifecycle_url":%q,"weight":0}`, newFakeLifecycle(t, "active").url())

	n := f.registerBody(t, body)

	assert.Equal(t, 0, n.Weight)
}

func TestRelayNodes_should_set_the_weight(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-weight-set")
	id := f.register(t, "us-east", newFakeLifecycle(t, "active").url(), "turn:a.example.com:3478")

	resp, body := f.admin(t, http.MethodPatch, fmt.Sprintf("/v1/admin/relay-nodes/%d", id), `{"weight":10}`)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var n relaynode.Node
	require.NoError(t, json.Unmarshal(body, &n))
	assert.Equal(t, 10, n.Weight)
	nodes, err := f.store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, 10, nodes[0].Weight)
}

func TestRelayNodes_should_refuse_a_weight_for_a_retired_node(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-weight-retired")
	id := f.register(t, "us-east", newFakeLifecycle(t, "active").url(), "turn:a.example.com:3478")
	f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")

	resp, _ := f.admin(t, http.MethodPatch, fmt.Sprintf("/v1/admin/relay-nodes/%d", id), `{"weight":10}`)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestRelayNodes_should_refuse_a_weight_of_101(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-nodes-weight-101")
	id := f.register(t, "us-east", newFakeLifecycle(t, "active").url(), "turn:a.example.com:3478")

	resp, _ := f.admin(t, http.MethodPatch, fmt.Sprintf("/v1/admin/relay-nodes/%d", id), `{"weight":101}`)

	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
}

// newAtCapFixture returns a fixture whose tenant is at its monthly session allowance,
// with one active node and one draining node.
func newAtCapFixture(t *testing.T, name string) (f *relayNodesFixture, activeURL, drainingURL string) {
	t.Helper()
	f = newRelayNodesFixture(t, name, func(d *httpapi.Deps) {
		d.RelayMeter = relaymeter.New(d.Pool, nil, "")
		d.RelayMoveChecker = relaynode.NewStore(d.Pool)
	})
	_, err := f.c.bootstrapPool.Exec(t.Context(),
		`UPDATE tenants SET enforce_quotas = true WHERE name = $1`, "tenant-"+name)
	require.NoError(t, err)
	_, err = f.c.bootstrapPool.Exec(t.Context(),
		`INSERT INTO relay_session_usage (tenant_id, month, sessions)
		 SELECT id, date_trunc('month', now() AT TIME ZONE 'UTC')::date, 1000 FROM tenants WHERE name = $1`,
		"tenant-"+name)
	require.NoError(t, err)
	activeURL, _, activeLC := startLifecycleRelay(t, f.issuer)
	f.register(t, "us-east", activeLC, activeURL)
	drainingURL = "turn:draining.example.com:3478"
	f.register(t, "us-east", newFakeLifecycle(t, "draining").url(), drainingURL)
	f.probe(t)
	return f, activeURL, drainingURL
}

func TestRelayNodes_should_issue_a_move_from_a_draining_relay_at_the_cap(t *testing.T) {
	f, _, drainingURL := newAtCapFixture(t, "relay-move-cap")

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from="+url.QueryEscape(drainingURL))

	assert.Equal(t, http.StatusOK, code)
}

func TestRelayNodes_should_refuse_a_move_from_an_active_relay_at_the_cap(t *testing.T) {
	f, activeURL, _ := newAtCapFixture(t, "relay-move-active")

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from="+url.QueryEscape(activeURL))

	assert.Equal(t, http.StatusForbidden, code)
}

func TestRelayNodes_should_refuse_a_move_from_an_unknown_relay_at_the_cap(t *testing.T) {
	f, _, _ := newAtCapFixture(t, "relay-move-unknown")

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from=turn:unknown.example.com:3478")

	assert.Equal(t, http.StatusForbidden, code)
}

func TestRelayNodes_should_issue_a_move_at_the_cap_after_a_failed_probe_of_the_draining_relay(t *testing.T) {
	f, _, _ := newAtCapFixture(t, "relay-move-failed-probe")
	lc := newFakeLifecycle(t, "draining")
	f.register(t, "us-east", lc.url(), "turn:flapping.example.com:3478")
	f.probe(t)
	lc.code.Store(http.StatusServiceUnavailable)
	f.probe(t)

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from=turn:flapping.example.com:3478")

	assert.Equal(t, http.StatusOK, code)
}

// drainAge sets the start of the drain of a node to the past.
func (f *relayNodesFixture) drainAge(t *testing.T, id int64, age time.Duration) {
	t.Helper()
	_, err := f.c.bootstrapPool.Exec(t.Context(),
		`UPDATE relay_nodes SET draining_since = now() - make_interval(secs => $2) WHERE id = $1`, id, age.Seconds())
	require.NoError(t, err)
}

const goneRelayURL = "turn:gone.example.com:3478"

func TestRelayNodes_should_refuse_a_move_from_a_relay_that_is_gone_for_a_day(t *testing.T) {
	f, _, _ := newAtCapFixture(t, "relay-move-gone")
	lc := newFakeLifecycle(t, "draining")
	id := f.register(t, "us-east", lc.url(), goneRelayURL)
	f.probe(t)
	lc.srv.Close()
	f.drainAge(t, id, 24*time.Hour)
	f.probe(t)

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from="+url.QueryEscape(goneRelayURL))

	assert.Equal(t, http.StatusForbidden, code)
}

func TestRelayNodes_should_issue_a_move_at_the_cap_after_the_draining_relay_is_retired(t *testing.T) {
	f, _, _ := newAtCapFixture(t, "relay-move-retired")
	id := f.register(t, "us-east", newFakeLifecycle(t, "draining").url(), goneRelayURL)
	f.probe(t)
	f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from="+url.QueryEscape(goneRelayURL))

	assert.Equal(t, http.StatusOK, code)
}

// The players were told to move, so the move is free, also when the operator
// registers the replacement early.
func TestRelayNodes_should_issue_a_move_at_the_cap_after_the_address_is_registered_again(t *testing.T) {
	f, _, _ := newAtCapFixture(t, "relay-move-registered-again")
	id := f.register(t, "us-east", newFakeLifecycle(t, "active").url(), goneRelayURL)
	f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")
	f.register(t, "eu-west", newFakeLifecycle(t, "active").url(), goneRelayURL)
	f.probe(t)

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from="+url.QueryEscape(goneRelayURL))

	assert.Equal(t, http.StatusOK, code)
}

func TestRelayNodes_should_issue_a_move_after_a_retire_long_after_an_earlier_drain(t *testing.T) {
	f, _, _ := newAtCapFixture(t, "relay-move-retire-later")
	lc := newFakeLifecycle(t, "draining")
	id := f.register(t, "us-east", lc.url(), goneRelayURL)
	f.probe(t)
	lc.state.Store("active")
	f.probe(t)
	f.drainAge(t, id, 24*time.Hour)
	f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from="+url.QueryEscape(goneRelayURL))

	assert.Equal(t, http.StatusOK, code)
}

// A probe can miss the draining state of a relay that stops at once.
func TestRelayNodes_should_issue_a_move_when_the_first_probe_of_a_drain_reads_stopping(t *testing.T) {
	f, _, _ := newAtCapFixture(t, "relay-move-stopping")
	lc := newFakeLifecycle(t, "draining")
	id := f.register(t, "us-east", lc.url(), goneRelayURL)
	f.probe(t)
	lc.state.Store("active")
	f.probe(t)
	f.drainAge(t, id, 24*time.Hour)
	lc.state.Store("stopping")
	f.probe(t)

	code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from="+url.QueryEscape(goneRelayURL))

	assert.Equal(t, http.StatusOK, code)
}

func TestRelayNodes_should_issue_a_move_at_the_cap_after_the_drain_changed(t *testing.T) {
	for _, state := range []string{"active", "stopping"} {
		t.Run(state, func(t *testing.T) {
			f, _, _ := newAtCapFixture(t, "relay-move-then-"+state)
			lc := newFakeLifecycle(t, "draining")
			f.register(t, "us-east", lc.url(), goneRelayURL)
			f.probe(t)
			lc.state.Store(state)
			f.probe(t)

			code, _ := f.credentialsAt(t, "/v1/relay/credentials?move_from="+url.QueryEscape(goneRelayURL))

			assert.Equal(t, http.StatusOK, code)
		})
	}
}

// drainFunc is a relaynode.DrainNotifier.
type drainFunc func(relaynode.Node, time.Time)

func (f drainFunc) RelayDraining(_ context.Context, n relaynode.Node, moveBy time.Time) { f(n, moveBy) }

type drainNotices struct {
	nodes  []int64
	moveBy []time.Time
}

func (f *relayNodesFixture) recordNotices() *drainNotices {
	got := &drainNotices{}
	f.monitor.WithDrainNotifier(drainFunc(func(n relaynode.Node, moveBy time.Time) {
		got.nodes = append(got.nodes, n.ID)
		got.moveBy = append(got.moveBy, moveBy)
	}))
	return got
}

func TestRelayNodes_should_notify_a_drain_when_a_probe_failed_before_it_was_seen(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-failed-probe")
	lc := newFakeLifecycle(t, "active")
	id := f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")
	got := f.recordNotices()
	f.probe(t)
	lc.code.Store(http.StatusServiceUnavailable)
	f.probe(t)
	lc.code.Store(http.StatusOK)
	lc.state.Store("draining")

	f.probe(t)
	f.probe(t)

	assert.Equal(t, []int64{id}, got.nodes)
}

// A send can fail, and a player can connect later.
func TestRelayNodes_should_notify_a_drain_again_with_the_same_time(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-again")
	id := f.register(t, "us-east", newFakeLifecycle(t, "draining").url(), "turn:a.example.com:3478")
	got := f.recordNotices()
	f.probe(t)
	_, err := f.c.bootstrapPool.Exec(t.Context(),
		`UPDATE relay_nodes SET draining_since = draining_since - interval '2 minutes', drain_notified_at = drain_notified_at - interval '2 minutes' WHERE id = $1`, id)
	require.NoError(t, err)

	f.probe(t)

	require.Len(t, got.moveBy, 2)
	assert.WithinDuration(t, got.moveBy[0].Add(-2*time.Minute), got.moveBy[1], time.Millisecond)
}

func TestRelayNodes_should_not_notify_a_drain_after_the_move_time(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-late")
	id := f.register(t, "us-east", newFakeLifecycle(t, "draining").url(), "turn:a.example.com:3478")
	f.probe(t)
	f.drainAge(t, id, relaynode.MoveWindow+time.Second)
	got := f.recordNotices()

	f.probe(t)

	assert.Empty(t, got.nodes)
}

func TestRelayNodes_should_notify_when_a_node_is_retired_before_a_probe_sees_the_drain(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-retired")
	id := f.register(t, "us-east", newFakeLifecycle(t, "active").url(), "turn:a.example.com:3478")
	f.probe(t)
	got := f.recordNotices()
	f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")

	f.probe(t)

	assert.Equal(t, []int64{id}, got.nodes)
}

// nextNotice makes the next notice of a drain due.
func (f *relayNodesFixture) nextNotice(t *testing.T, id int64) {
	t.Helper()
	_, err := f.c.bootstrapPool.Exec(t.Context(),
		`UPDATE relay_nodes SET draining_since = draining_since - interval '2 minutes', drain_notified_at = drain_notified_at - interval '2 minutes' WHERE id = $1`, id)
	require.NoError(t, err)
}

func TestRelayNodes_should_notify_a_drain_again_after_the_replacement_is_registered(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-replacement")
	id := f.register(t, "us-east", newFakeLifecycle(t, "draining").url(), goneRelayURL)
	f.probe(t)
	f.register(t, "us-east", newFakeLifecycle(t, "active").url(), goneRelayURL)
	f.nextNotice(t, id)
	got := f.recordNotices()

	f.probe(t)

	assert.Equal(t, []int64{id}, got.nodes)
}

func TestRelayNodes_should_not_notify_after_the_same_relay_is_registered_again(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-same-relay")
	lc := newFakeLifecycle(t, "active")
	id := f.register(t, "us-east", lc.url(), goneRelayURL)
	f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")
	f.register(t, "eu-west", lc.url(), goneRelayURL)
	got := f.recordNotices()

	f.probe(t)

	assert.Empty(t, got.nodes)
}

// A node that an earlier release retired has no drain time.
func TestRelayNodes_should_not_notify_when_an_old_retired_node_is_retired_again(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-old-retired")
	id := f.register(t, "us-east", newFakeLifecycle(t, "active").url(), goneRelayURL)
	retire := fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id)
	f.admin(t, http.MethodPost, retire, "")
	_, err := f.c.bootstrapPool.Exec(t.Context(), `UPDATE relay_nodes SET draining_since = NULL WHERE id = $1`, id)
	require.NoError(t, err)
	got := f.recordNotices()

	f.admin(t, http.MethodPost, retire, "")
	f.probe(t)

	assert.Empty(t, got.nodes)
}

func TestRelayNodes_should_not_notify_after_the_relay_is_back(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-back")
	lc := newFakeLifecycle(t, "draining")
	id := f.register(t, "us-east", lc.url(), goneRelayURL)
	f.probe(t)
	lc.state.Store("active")
	f.nextNotice(t, id)
	got := f.recordNotices()

	f.probe(t)

	assert.Empty(t, got.nodes)
}

func TestRelayNodes_should_give_the_full_time_for_a_second_drain(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-second-drain")
	lc := newFakeLifecycle(t, "draining")
	id := f.register(t, "us-east", lc.url(), goneRelayURL)
	f.probe(t)
	lc.state.Store("active")
	f.probe(t)
	f.nextNotice(t, id)
	lc.state.Store("draining")
	got := f.recordNotices()

	f.probe(t)

	require.Len(t, got.moveBy, 1)
	assert.WithinDuration(t, time.Now().Add(relaynode.MoveWindow), got.moveBy[0], 30*time.Second)
}

func TestRelayNodes_should_not_notify_a_drain_of_a_process_that_is_no_relay(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-role")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"role":"api","state":"draining","active_work":1}`))
	}))
	t.Cleanup(srv.Close)
	f.register(t, "us-east", srv.URL+"/lifecycle", "turn:a.example.com:3478")
	got := f.recordNotices()

	f.probe(t)

	assert.Empty(t, got.nodes)
}

func TestRelayNodes_should_not_advertise_an_active_node_after_a_failed_probe(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-failed-probe")
	lc := newFakeLifecycle(t, "active")
	f.register(t, "us-east", lc.url(), "turn:a.example.com:3478")
	f.probe(t)
	lc.code.Store(http.StatusServiceUnavailable)
	f.probe(t)

	code, _ := f.credentials(t, "us-east")

	assert.Equal(t, http.StatusServiceUnavailable, code)
}

// The relay restarts on the same address. Until its first answer, the players of
// the old node must still hear that they have to move.
func TestRelayNodes_should_notify_a_drain_until_the_new_node_answers(t *testing.T) {
	f := newRelayNodesFixture(t, "relay-notice-restart")
	lc := newFakeLifecycle(t, "draining")
	id := f.register(t, "us-east", lc.url(), goneRelayURL)
	f.probe(t)
	f.admin(t, http.MethodPost, fmt.Sprintf("/v1/admin/relay-nodes/%d/retire", id), "")
	lc.code.Store(http.StatusServiceUnavailable)
	f.register(t, "us-east", lc.url(), goneRelayURL)
	f.nextNotice(t, id)
	got := f.recordNotices()
	f.probe(t)
	whileDown := len(got.nodes)
	lc.code.Store(http.StatusOK)
	lc.state.Store("active")
	f.probe(t)
	f.nextNotice(t, id)

	f.probe(t)

	assert.Equal(t, []int{1, 1}, []int{whileDown, len(got.nodes)}, "notices: before the answer, after it")
}
