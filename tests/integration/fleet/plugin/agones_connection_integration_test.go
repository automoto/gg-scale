//go:build integration

package plugin_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/status"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetbuild "github.com/automoto/gg-scale/internal/fleet/build"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// agonesBodyMarker is a text that a hostile cluster puts in its answers.
const agonesBodyMarker = "AGONES-BODYMARKER-41c2"

// tenantCluster is the fake Kubernetes API of a tenant. It adds to
// fakeCluster the access reviews, a count of the TCP connections it
// accepted, and modes that answer each request with an error or a
// redirect.
type tenantCluster struct {
	*fakeCluster
	srv *httptest.Server

	mu       sync.Mutex
	conns    int
	requests int
	auths    []string // the Authorization header of each request
	fail     int
	redirect string
	denyVerb string // an access review of this verb is not allowed
}

// newTenantCluster starts a tenant cluster on 127.0.0.1.
func newTenantCluster(t *testing.T) *tenantCluster {
	t.Helper()
	return startTenantCluster(t, nil)
}

// startTenantCluster starts a tenant cluster on l, or on 127.0.0.1 when l
// is nil.
func startTenantCluster(t *testing.T, l net.Listener) *tenantCluster {
	t.Helper()
	c := &tenantCluster{fakeCluster: &fakeCluster{}}
	c.srv = httptest.NewUnstartedServer(c.handler())
	if l != nil {
		_ = c.srv.Listener.Close()
		c.srv.Listener = l
	}
	c.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s != http.StateNew {
			return
		}
		c.mu.Lock()
		c.conns++
		c.mu.Unlock()
	}
	c.srv.StartTLS()
	t.Cleanup(c.srv.Close)
	return c
}

func (c *tenantCluster) handler() http.Handler {
	inner := c.fakeCluster.handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		c.mu.Lock()
		c.requests++
		c.auths = append(c.auths, auth)
		fail, redirect := c.fail, c.redirect
		c.mu.Unlock()
		switch {
		case redirect != "":
			http.Redirect(w, r, redirect+r.URL.Path, http.StatusFound)
		case fail != 0:
			w.Header().Set("X-Echo", agonesBodyMarker+" "+auth)
			w.Header().Set("Warning", `299 - "`+agonesBodyMarker+" "+auth+`"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fail)
			_ = json.NewEncoder(w).Encode(metav1.Status{
				TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
				Status:   metav1.StatusFailure, Code: int32(fail),
				Reason:  metav1.StatusReason(agonesBodyMarker),
				Message: agonesBodyMarker + " " + auth,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews"):
			c.fakeCluster.mu.Lock()
			c.auth = append(c.auth, auth)
			c.fakeCluster.mu.Unlock()
			var review authorizationv1.SelfSubjectAccessReview
			_ = json.NewDecoder(r.Body).Decode(&review)
			review.TypeMeta = metav1.TypeMeta{Kind: "SelfSubjectAccessReview", APIVersion: "authorization.k8s.io/v1"}
			allowed := true
			if a := review.Spec.ResourceAttributes; a != nil {
				c.mu.Lock()
				allowed = a.Verb != c.denyVerb
				c.mu.Unlock()
			}
			review.Status = authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}
			writeJSON(w, review)
		default:
			inner.ServeHTTP(w, r)
		}
	})
}

func (c *tenantCluster) set(f func(c *tenantCluster)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

func (c *tenantCluster) counts() (conns, requests int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conns, c.requests
}

func (c *tenantCluster) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.srv.Certificate().Raw}))
}

// agonesConn is a connection of tenant 1, project 7 to the cluster at
// apiURL.
func agonesConn(apiURL, caPEM, token string) *fleet.Connection {
	return &fleet.Connection{
		ID: 9, Version: 2, TenantID: 1, ProjectID: 7,
		Settings: map[string]string{"api_url": apiURL, "namespace": "tenant-ns", "ca_certificate": caPEM},
		Secrets:  fleet.Secrets{"service_account_token": token},
	}
}

// markerToken is a token that no other test uses.
func markerToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return "tok-AGONESMARKER-" + hex.EncodeToString(b)
}

// port is the port of the cluster c.
func (c *tenantCluster) port() uint16 {
	return uint16(c.srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a TCP port fits
}

// projectAgones starts the built Agones plugin as a project plugin through
// the server builder, with the host port list ports
// (FLEET_CONNECTION_ALLOWED_PORTS) and allow-list allowed. platform, when
// set, is the platform cluster of the plugin (FLEET_BACKEND=plugin:agones);
// else the plugin runs without one.
func projectAgones(t *testing.T, platform *fakeCluster, ports []uint16, allowed ...string) fleet.Backend {
	t.Helper()
	cfg := fleetbuild.Config{
		PluginDir:       buildAgonesPlugin(t),
		ProjectPlugins:  []string{"agones"},
		AllowedCIDRs:    allowed,
		AllowedPorts:    ports,
		ClientCacheSize: 16,
		ClientIdleTTL:   time.Minute,
	}
	if platform != nil {
		srv := httptest.NewTLSServer(platform.handler())
		t.Cleanup(srv.Close)
		caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		cfg.Backend = "plugin:agones"
		cfg.AgonesNS = "games"
		cfg.AgonesProjectIsolation = true
		cfg.K3sAPIURL = srv.URL
		cfg.K3sSAToken = fakeClusterToken
		cfg.K3sCACertB64 = base64.StdEncoding.EncodeToString(caPEM)
	}
	b, err := fleetbuild.NewBackends(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	return b.Project["plugin:agones"]
}

// agonesCalls are the calls of the backend with conn, each returning its
// error.
func agonesCalls(ctx context.Context, be fleet.Backend, conn *fleet.Connection) map[string]func() error {
	return map[string]func() error{
		"allocate": func() error {
			_, err := be.Allocate(ctx, conn, fleet.AllocationRequest{
				TenantID: 1, ProjectID: 7, Config: map[string]string{"fleet_name": "doomerang"},
				Labels: map[string]string{fleet.ResolutionLabel: "mm_1"},
			})
			return err
		},
		"deallocate": func() error { return be.Deallocate(ctx, conn, 1, "tenant-ns/gs-1") },
		"status": func() error {
			_, err := be.Status(ctx, conn, 1, "tenant-ns/gs-1")
			return err
		},
		"watch": func() error {
			watchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			ch, err := be.Watch(watchCtx, conn, 1, "tenant-ns/gs-1")
			if err != nil {
				return err
			}
			for upd := range ch {
				if upd.Err != nil {
					return upd.Err
				}
			}
			return nil
		},
		"health check": func() error { return be.HealthCheck(ctx, conn) },
		"cleanup": func() error {
			return be.(fleet.ResolutionCleaner).CleanupResolution(ctx, conn, 7, "mm_1", nil)
		},
		"list": func() error {
			_, err := be.(fleet.ServerLister).ListServers(ctx, conn)
			return err
		},
		"test connection": func() error {
			_, err := be.(fleet.ConnectionBackend).TestConnection(ctx, conn)
			return err
		},
	}
}

// A call with a connection reaches the cluster of that connection, with its
// token and its namespace, and never the platform cluster. The host checks
// the echo of the connection in each answer, so a call that passes had it.
func TestAgonesPlugin_connection_calls_should_reach_only_the_cluster_of_the_connection(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	platform := &fakeCluster{}
	tenant := newTenantCluster(t)
	token := markerToken(t)
	be := projectAgones(t, platform, []uint16{tenant.port()}, "127.0.0.0/8")
	conn := agonesConn(tenant.srv.URL, tenant.caPEM(), token)

	for name, call := range agonesCalls(t.Context(), be, conn) {
		t.Run("should_serve_"+strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			assert.NoError(t, call())
		})
	}

	snap := tenant.snapshot()
	t.Run("should_send_only_the_token_of_the_connection", func(t *testing.T) {
		tokens := map[string]bool{}
		for _, a := range snap.auth {
			tokens[a] = true
		}
		assert.Equal(t, map[string]bool{"Bearer " + token: true}, tokens)
	})
	t.Run("should_allocate_in_the_namespace_of_the_connection", func(t *testing.T) {
		require.NotEmpty(t, snap.allocations)
		assert.Equal(t, "tenant-ns", snap.allocations[0].namespace)
	})
	t.Run("should_send_nothing_to_the_platform_cluster", func(t *testing.T) {
		assert.Empty(t, platform.snapshot().auth)
	})
}

func TestAgonesPlugin_without_a_platform_cluster_should_serve_only_connection_calls(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	tenant := newTenantCluster(t)
	be := projectAgones(t, nil, []uint16{tenant.port()}, "127.0.0.0/8")

	platformErr := be.HealthCheck(t.Context(), nil)
	connErr := be.HealthCheck(t.Context(), agonesConn(tenant.srv.URL, tenant.caPEM(), markerToken(t)))

	assert.Equal(t, []any{true, nil}, []any{errors.Is(platformErr, fleet.ErrNoPlatformDefault), connErr})
}

// The host keys its permission list by the name that the plugin answers,
// not by the launch name: the name of a missing permission reaches the
// caller, and not the stand-in for an unknown name.
func TestAgonesPlugin_connection_test_should_name_a_missing_permission(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	tenant := newTenantCluster(t)
	tenant.set(func(c *tenantCluster) { c.denyVerb = "delete" })
	be := projectAgones(t, nil, []uint16{tenant.port()}, "127.0.0.0/8")

	res, err := be.(fleet.ConnectionBackend).TestConnection(t.Context(), agonesConn(tenant.srv.URL, tenant.caPEM(), markerToken(t)))

	require.NoError(t, err)
	assert.Equal(t, []string{"delete gameservers.agones.dev"}, res.MissingPermissions)
}

// The port list of the host reaches the plugin: an address on a port that
// the host does not allow is refused before any request. The cluster is on a
// free port that the system gives; the host list holds only 443, which is
// never that port. (The test that names a missing permission shows the
// other side: with its port in the host list, the plugin connects.)
func TestAgonesPlugin_should_refuse_a_port_outside_the_host_port_list_before_any_request(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tenant := startTenantCluster(t, l)
	require.NotEqual(t, uint16(443), tenant.port())
	be := projectAgones(t, nil, []uint16{443}, "127.0.0.0/8")

	err = be.HealthCheck(t.Context(), agonesConn(tenant.srv.URL, tenant.caPEM(), markerToken(t)))

	conns, requests := tenant.counts()
	assert.Equal(t, []any{true, 0, 0}, []any{errors.Is(err, fleet.ErrConnectionAddressRefused), conns, requests})
}

// Each address that the policy refuses is refused before any request is
// sent.
func TestAgonesPlugin_should_refuse_an_address_outside_the_allow_list_before_any_request(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	tenant := newTenantCluster(t)
	be := projectAgones(t, nil, []uint16{tenant.port()})

	err := be.HealthCheck(t.Context(), agonesConn(tenant.srv.URL, tenant.caPEM(), markerToken(t)))

	conns, requests := tenant.counts()
	assert.Equal(t, []any{true, 0, 0}, []any{errors.Is(err, fleet.ErrConnectionAddressRefused), conns, requests})
}

// unspecifiedURL is the URL of the cluster c with the unspecified address
// 0.0.0.0, which no allow-list opens. A dial to 0.0.0.0 reaches this host
// only, so a broken check sends no packet to another host: it reaches the
// listener of c, which counts it. (A metadata address would send a packet
// on the network; the unit tests check it with a loopback dialer.)
func unspecifiedURL(t *testing.T, c *tenantCluster) string {
	t.Helper()
	u, err := url.Parse(c.srv.URL)
	require.NoError(t, err)
	return "https://0.0.0.0:" + u.Port()
}

func TestAgonesPlugin_should_refuse_an_address_that_no_allow_list_opens(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	tenant := newTenantCluster(t)
	be := projectAgones(t, nil, []uint16{tenant.port()}, "0.0.0.0/8", "127.0.0.0/8")

	err := be.HealthCheck(t.Context(), agonesConn(unspecifiedURL(t, tenant), tenant.caPEM(), markerToken(t)))

	conns, requests := tenant.counts()
	assert.Equal(t, []any{true, 0, 0}, []any{errors.Is(err, fleet.ErrConnectionAddressRefused), conns, requests})
}

func TestAgonesPlugin_should_refuse_a_name_that_resolves_to_a_private_address(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	tenant := newTenantCluster(t)
	u, err := url.Parse(tenant.srv.URL)
	require.NoError(t, err)
	be := projectAgones(t, nil, []uint16{tenant.port()})

	err = be.HealthCheck(t.Context(), agonesConn("https://localhost:"+u.Port(), tenant.caPEM(), markerToken(t)))

	conns, requests := tenant.counts()
	assert.Equal(t, []any{true, 0, 0}, []any{errors.Is(err, fleet.ErrConnectionAddressRefused), conns, requests})
}

// The cluster on 127.0.0.1 (allowed) redirects to a server on ::1, which
// the allow-list does not open. The second server gets nothing.
func TestAgonesPlugin_should_refuse_a_redirect_to_a_refused_address(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback on this host")
	}
	target := startTenantCluster(t, l)
	tenant := newTenantCluster(t)
	tenant.set(func(c *tenantCluster) { c.redirect = target.srv.URL })
	be := projectAgones(t, nil, []uint16{tenant.port(), target.port()}, "127.0.0.0/8")

	err = be.HealthCheck(t.Context(), agonesConn(tenant.srv.URL, tenant.caPEM(), markerToken(t)))

	conns, requests := target.counts()
	assert.Equal(t, []any{true, 0, 0}, []any{errors.Is(err, fleet.ErrConnectionAddressRefused), conns, requests})
}

// The plugin environment has a proxy, and the address is one that the
// allow-list does not open (0.0.0.0; Go sends a loopback address to no
// proxy, so the test cannot use one). Through the proxy the dialer check
// would see only the proxy address (allowed): the proxy gets nothing, and
// neither does the cluster.
func TestAgonesPlugin_should_not_send_a_connection_call_through_the_proxy_of_its_environment(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxy.Close() })
	var mu sync.Mutex
	accepted := 0
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted++
			mu.Unlock()
			_ = c.Close()
		}
	}()
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())
	tenant := newTenantCluster(t)
	be := projectAgones(t, nil, []uint16{tenant.port(), uint16(proxy.Addr().(*net.TCPAddr).Port)}, "127.0.0.0/8") //nolint:gosec // a TCP port fits

	err = be.HealthCheck(t.Context(), agonesConn(unspecifiedURL(t, tenant), tenant.caPEM(), markerToken(t)))

	conns, _ := tenant.counts()
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []any{true, 0, 0}, []any{errors.Is(err, fleet.ErrConnectionAddressRefused), accepted, conns})
}

// rawAgones starts the built plugin with go-plugin, the host logger at the
// trace level and a copy of all that the plugin prints, and returns the
// gRPC client of the plugin: a test sends requests as the host does and
// reads the plain answers, before the host maps them.
func rawAgones(t *testing.T, output io.Writer) fleetpb.FleetBackendClient {
	t.Helper()
	cmd := exec.Command(filepath.Join(buildAgonesPlugin(t), "ggscale-fleet-agones"))
	cmd.Env = []string{"GGSCALE_PLATFORM_DEFAULT=false", "GGSCALE_PLUGIN_CLIENT_CACHE_SIZE=16", "GGSCALE_PLUGIN_CLIENT_IDLE_TTL=1m"}
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig:  fleetplugin.Handshake,
		VersionedPlugins: fleetplugin.VersionedPlugins(nil),
		Cmd:              cmd,
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		AutoMTLS:         true,
		Logger:           hclog.New(&hclog.LoggerOptions{Level: hclog.Trace, Output: output}),
		Stderr:           output,
		SyncStderr:       output,
		SyncStdout:       output,
	})
	t.Cleanup(client.Kill)
	rpc, err := client.Client()
	require.NoError(t, err)
	require.Equal(t, fleetplugin.ProtocolV2, client.NegotiatedVersion())
	return fleetpb.NewFleetBackendClient(rpc.(*goplugin.GRPCClient).Conn)
}

// syncBuffer is a bytes.Buffer that many writers share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// rawConn is the connection field of a request to the cluster c, with the
// loopback network on the host allow-list and the port of c on the host
// port list.
func rawConn(c *tenantCluster, token string) *fleetpb.Connection {
	return &fleetpb.Connection{
		Id: 9, Version: 2, TenantId: 1, ProjectId: 7,
		Settings:     map[string]string{"api_url": c.srv.URL, "namespace": "tenant-ns", "ca_certificate": c.caPEM()},
		Secrets:      map[string]string{"service_account_token": token},
		AllowedCidrs: []string{"127.0.0.0/8"},
		AllowedPorts: []uint32{uint32(c.port())},
	}
}

// rawAnswer is what one raw call answered: the echo of a success, or the
// text and the echo detail of a failed status.
type rawAnswer struct {
	echo *fleetpb.ConnectionEcho
	text string
}

func rawCalls(ctx context.Context, client fleetpb.FleetBackendClient, conn *fleetpb.Connection) map[string]rawAnswer {
	answer := func(echo *fleetpb.ConnectionEcho, err error) rawAnswer {
		if err == nil {
			return rawAnswer{echo: echo}
		}
		s, _ := status.FromError(err)
		a := rawAnswer{text: s.Message()}
		for _, d := range s.Details() {
			if e, ok := d.(*fleetpb.ConnectionEcho); ok {
				a.echo = e
			}
		}
		return a
	}
	out := map[string]rawAnswer{}
	alloc, err := client.Allocate(ctx, &fleetpb.AllocateRequest{Connection: conn, Request: &fleetpb.AllocationRequest{
		TenantId: 1, ProjectId: 7, Config: map[string]string{"fleet_name": "doomerang"},
	}})
	out["allocate"] = answer(alloc.GetEcho(), err)
	dealloc, err := client.Deallocate(ctx, &fleetpb.DeallocateRequest{Connection: conn, AllocationId: 1, BackendRef: "tenant-ns/gs-1"})
	out["deallocate"] = answer(dealloc.GetEcho(), err)
	st, err := client.Status(ctx, &fleetpb.StatusRequest{Connection: conn, AllocationId: 1, BackendRef: "tenant-ns/gs-1"})
	out["status"] = answer(st.GetEcho(), err)
	health, err := client.HealthCheck(ctx, &fleetpb.HealthCheckRequest{Connection: conn})
	out["health check"] = answer(health.GetEcho(), err)
	cleanup, err := client.CleanupResolution(ctx, &fleetpb.CleanupResolutionRequest{Connection: conn, ProjectId: 7, ResolutionId: "mm_1"})
	out["cleanup"] = answer(cleanup.GetEcho(), err)
	list, err := client.ListServers(ctx, &fleetpb.ListServersRequest{Connection: conn})
	out["list"] = answer(list.GetEcho(), err)
	test, err := client.TestConnection(ctx, &fleetpb.TestConnectionRequest{Connection: conn})
	out["test connection"] = answer(test.GetEcho(), err)
	watchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stream, err := client.Watch(watchCtx, &fleetpb.WatchRequest{Connection: conn, AllocationId: 1, BackendRef: "tenant-ns/gs-1"})
	if err == nil {
		var upd *fleetpb.StatusUpdate
		upd, err = stream.Recv()
		if err == nil {
			out["watch"] = rawAnswer{echo: upd.GetEcho(), text: upd.GetErrorMessage()}
			return out
		}
	}
	out["watch"] = answer(nil, err)
	return out
}

func TestAgonesPlugin_each_answer_should_carry_the_echo_of_the_connection(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	tenant := newTenantCluster(t)
	client := rawAgones(t, io.Discard)

	answers := rawCalls(t.Context(), client, rawConn(tenant, markerToken(t)))

	for name, a := range answers {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			assert.Equal(t, []any{"", int64(9), int64(2)}, []any{a.text, a.echo.GetConnectionId(), a.echo.GetConnectionVersion()})
		})
	}
}

// A cluster that answers with errors, the marker in the body and in the
// headers (a Warning header too), and the token echoed back, or with a
// redirect. Neither the marker nor the token may reach an answer of the
// plugin or anything that it prints, with the host logger at the trace
// level.
func TestAgonesPlugin_marker_secret_should_not_leave_the_plugin(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	output := &syncBuffer{}
	client := rawAgones(t, output)
	token := markerToken(t)
	target := newTenantCluster(t)
	modes := map[string]func(c *tenantCluster){
		"401":      func(c *tenantCluster) { c.fail = http.StatusUnauthorized },
		"403":      func(c *tenantCluster) { c.fail = http.StatusForbidden },
		"500":      func(c *tenantCluster) { c.fail = http.StatusInternalServerError },
		"503":      func(c *tenantCluster) { c.fail = http.StatusServiceUnavailable },
		"redirect": func(c *tenantCluster) { c.redirect = target.srv.URL },
	}
	var texts []string
	var reached []string
	for name, mode := range modes {
		tenant := newTenantCluster(t)
		tenant.set(mode)
		for call, a := range rawCalls(t.Context(), client, rawConn(tenant, token)) {
			texts = append(texts, name+" "+call+": "+a.text)
		}
		tenant.mu.Lock()
		reached = append(reached, tenant.auths...)
		tenant.mu.Unlock()
	}
	all := strings.Join(texts, "\n") + "\n" + output.String()

	t.Run("should_have_sent_the_token_to_the_clusters", func(t *testing.T) {
		assert.Contains(t, reached, "Bearer "+token)
	})
	t.Run("should_see_the_trace_output_of_the_plugin_host", func(t *testing.T) {
		assert.Contains(t, output.String(), "[TRACE]")
	})
	t.Run("should_not_put_the_token_in_an_answer_or_the_output", func(t *testing.T) {
		assert.NotContains(t, all, token)
	})
	t.Run("should_not_put_text_of_the_cluster_in_an_answer_or_the_output", func(t *testing.T) {
		assert.NotContains(t, all, agonesBodyMarker)
	})
	t.Run("should_not_follow_the_redirect", func(t *testing.T) {
		conns, requests := target.counts()
		assert.Equal(t, []int{0, 0}, []int{conns, requests})
	})
}
