//go:build integration

package controlpanel_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	fleetbuild "github.com/automoto/gg-scale/internal/fleet/build"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/netguard"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// kubeEchoMarker is a text that a hostile Kubernetes API puts in each error
// answer, next to the Authorization header that it got.
const kubeEchoMarker = "KUBE-ECHO-MARKER-9d41"

// kubeAPI is the fake Kubernetes API of a tenant cluster: the part that the
// Agones plugin calls with a connection. It takes only the tokens in valid;
// each other token gets a 401 that echoes it. A mode answers each request
// with an error or a redirect, or makes each stop fail. It counts the TCP
// connections that it accepted and keeps the Authorization header of each
// request.
type kubeAPI struct {
	srv *httptest.Server

	mu       sync.Mutex
	conns    int
	auths    []string // the Authorization header of each request
	okAuths  []string // the Authorization header of each request answered 2xx
	deletes  []string
	valid    map[string]bool
	fail     int
	redirect string
	// stopFails makes a game server look gone (404 to a read, no server in
	// a list) and fails each delete with a 500 that echoes the token.
	stopFails bool
	allocated int
}

// newKubeAPI starts a fake API on 127.0.0.1 that takes the tokens valid.
func newKubeAPI(t *testing.T, valid ...string) *kubeAPI {
	t.Helper()
	k := &kubeAPI{valid: map[string]bool{}}
	for _, v := range valid {
		k.valid[v] = true
	}
	k.srv = httptest.NewUnstartedServer(http.HandlerFunc(k.serve))
	k.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s != http.StateNew {
			return
		}
		k.mu.Lock()
		k.conns++
		k.mu.Unlock()
	}
	k.srv.StartTLS()
	t.Cleanup(k.srv.Close)
	return k
}

func (k *kubeAPI) set(f func(k *kubeAPI)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	f(k)
}

// normal takes the API out of each error mode.
func (k *kubeAPI) normal() {
	k.set(func(k *kubeAPI) { k.fail, k.redirect, k.stopFails = 0, "", false })
}

func (k *kubeAPI) port() uint16 {
	return uint16(k.srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a TCP port fits
}

func (k *kubeAPI) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k.srv.Certificate().Raw}))
}

// counts returns the accepted TCP connections and the requests.
func (k *kubeAPI) counts() (conns, requests int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.conns, len(k.auths)
}

// seen returns the Authorization headers of all requests and of the requests
// answered 2xx.
func (k *kubeAPI) seen() (all, ok []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.auths...), append([]string(nil), k.okAuths...)
}

// started returns the number of game servers that the API allocated and the
// game servers that it deleted.
func (k *kubeAPI) started() (allocated int, deleted []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.allocated, append([]string(nil), k.deletes...)
}

// echo answers an error that holds the marker and the Authorization header
// in the body and in two headers.
func echo(w http.ResponseWriter, status int, auth string) {
	w.Header().Set("X-Echo", kubeEchoMarker+" "+auth)
	w.Header().Set("Warning", `299 - "`+kubeEchoMarker+" "+auth+`"`)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Code: int32(status), //nolint:gosec // an HTTP status fits
		Reason:  metav1.StatusReason(kubeEchoMarker + " " + auth),
		Message: kubeEchoMarker + " " + auth,
	})
}

func (k *kubeAPI) serve(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	k.mu.Lock()
	k.auths = append(k.auths, auth)
	fail, redirect, stopFails := k.fail, k.redirect, k.stopFails
	valid := k.valid[strings.TrimPrefix(auth, "Bearer ")]
	k.mu.Unlock()
	switch {
	case redirect != "":
		http.Redirect(w, r, redirect+r.URL.Path, http.StatusFound)
		return
	case fail != 0:
		echo(w, fail, auth)
		return
	case !valid:
		echo(w, http.StatusUnauthorized, auth)
		return
	}
	if stopFails && k.stopFailAnswer(w, r, auth) {
		return
	}
	k.mu.Lock()
	k.okAuths = append(k.okAuths, auth)
	k.mu.Unlock()
	k.answer(w, r)
}

// stopFailAnswer answers a request in the stopFails mode and reports
// whether it did.
func (k *kubeAPI) stopFailAnswer(w http.ResponseWriter, r *http.Request, auth string) bool {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodDelete:
		echo(w, http.StatusInternalServerError, auth)
		return true
	case r.Method == http.MethodGet && strings.Contains(path, "/gameservers/"):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status:   metav1.StatusFailure, Code: http.StatusNotFound, Reason: metav1.StatusReasonNotFound,
		})
		return true
	}
	return false
}

// answer is the answer of a cluster that works: the version, the access
// reviews (all allowed), an allocation, the read, delete and list of game
// servers.
func (k *kubeAPI) answer(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	ns := namespaceOf(path)
	switch {
	case r.Method == http.MethodGet && path == "/version":
		writeKubeJSON(w, map[string]string{"major": "1", "minor": "30", "gitVersion": "v1.30.0"})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/selfsubjectaccessreviews"):
		var review authorizationv1.SelfSubjectAccessReview
		_ = json.NewDecoder(r.Body).Decode(&review)
		review.TypeMeta = metav1.TypeMeta{Kind: "SelfSubjectAccessReview", APIVersion: "authorization.k8s.io/v1"}
		review.Status = authorizationv1.SubjectAccessReviewStatus{Allowed: true}
		writeKubeJSON(w, review)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/gameserverallocations"):
		k.allocate(w, r)
	case r.Method == http.MethodGet && strings.Contains(path, "/gameservers/"):
		writeKubeJSON(w, kubeGameServer(path[strings.LastIndex(path, "/")+1:], ns, agonesv1.GameServerStateAllocated))
	case r.Method == http.MethodDelete && strings.Contains(path, "/gameservers/"):
		k.mu.Lock()
		k.deletes = append(k.deletes, ns+"/"+path[strings.LastIndex(path, "/")+1:])
		k.mu.Unlock()
		writeKubeJSON(w, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/gameservers"):
		writeKubeJSON(w, agonesv1.GameServerList{TypeMeta: metav1.TypeMeta{Kind: "GameServerList", APIVersion: "agones.dev/v1"}})
	default:
		http.NotFound(w, r)
	}
}

func (k *kubeAPI) allocate(w http.ResponseWriter, r *http.Request) {
	var gsa allocationv1.GameServerAllocation
	if err := json.NewDecoder(r.Body).Decode(&gsa); err != nil {
		http.Error(w, "bad allocation", http.StatusBadRequest)
		return
	}
	k.mu.Lock()
	k.allocated++
	name := "gs-" + strconv.Itoa(k.allocated)
	k.mu.Unlock()
	gsa.TypeMeta = metav1.TypeMeta{Kind: "GameServerAllocation", APIVersion: "allocation.agones.dev/v1"}
	gsa.Status = allocationv1.GameServerAllocationStatus{
		State: allocationv1.GameServerAllocationAllocated, GameServerName: name,
		Address: "198.51.100.7", Ports: []agonesv1.GameServerStatusPort{{Name: "default", Port: 7777}},
	}
	writeKubeJSON(w, gsa)
}

// namespaceOf is the namespace in a request path, or "".
func namespaceOf(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if p == "namespaces" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func kubeGameServer(name, ns string, state agonesv1.GameServerState) agonesv1.GameServer {
	return agonesv1.GameServer{
		TypeMeta:   metav1.TypeMeta{Kind: "GameServer", APIVersion: "agones.dev/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       agonesv1.GameServerSpec{Ports: []agonesv1.GameServerPort{{Name: "default", Protocol: corev1.ProtocolUDP}}},
		Status:     agonesv1.GameServerStatus{State: state},
	}
}

func writeKubeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// agonesBinary builds cmd/ggscale-fleet-agones once for the package and
// gives the directory of the binary.
var agonesBinary struct {
	once sync.Once
	dir  string
	out  []byte
	err  error
}

// TestMain removes the built plugin after the tests of the package.
func TestMain(m *testing.M) {
	code := m.Run()
	if agonesBinary.dir != "" {
		_ = os.RemoveAll(agonesBinary.dir)
	}
	os.Exit(code)
}

func agonesPluginDir(t *testing.T) string {
	t.Helper()
	agonesBinary.once.Do(func() {
		dir, err := os.MkdirTemp("", "ggscale-controlpanel-agones-")
		if err != nil {
			agonesBinary.err = err
			return
		}
		agonesBinary.dir = dir
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "ggscale-fleet-agones"), "github.com/automoto/gg-scale/cmd/ggscale-fleet-agones")
		cmd.Env = os.Environ()
		agonesBinary.out, agonesBinary.err = cmd.CombinedOutput()
	})
	require.NoError(t, agonesBinary.err, "build the Agones plugin: %s", agonesBinary.out)
	return agonesBinary.dir
}

// countingAgones is the Agones plugin of the server with a count of its
// connection tests. Each other method is the method of the supervisor.
type countingAgones struct {
	*fleetplugin.Supervisor
	tests atomic.Int64
}

func (c *countingAgones) TestConnection(ctx context.Context, conn *fleet.Connection) (fleet.TestResult, error) {
	c.tests.Add(1)
	return c.Supervisor.TestConnection(ctx, conn)
}

// agonesWorldOptions are the settings of an agonesWorld.
type agonesWorldOptions struct {
	// allowed is FLEET_CONNECTION_ALLOWED_CIDRS; nil means 127.0.0.0/8.
	allowed []string
	// ports are more ports of FLEET_CONNECTION_ALLOWED_PORTS, next to the
	// port of the cluster.
	ports []uint16
	// resolver resolves the names of a URL at the save check; nil is the
	// system resolver.
	resolver netguard.Resolver
	// tokens are the tokens that the cluster takes.
	tokens []string
	// testsPerMinute is FLEET_CONNECTION_TESTS_PER_MINUTE; 0 is no limit.
	testsPerMinute int
}

// agonesWorld is the whole server with the real Agones plugin as a project
// plugin (FLEET_PROJECT_PLUGINS=agones) and no platform default: the
// pages, the management API and /metrics on one router, the fleet cleanup
// job in River, and the operator release. The server runs as ggscale_app.
// Tenant A has project a1 and the grants dedicated_servers,
// fleet_plugin_backend and fleet_connections.
//
// A test with a world is serial: its plugin process, River client and
// requests load the machine, and the parallel tests of the package, some
// with short time windows, must not run beside them. The parallel tests
// wait until all serial tests have ended.
type agonesWorld struct {
	t        *testing.T
	srv      *httptest.Server
	raw      *pgxpool.Pool // owner role, for the arrange and the checks
	app      *pgxpool.Pool
	pool     *db.Pool
	authz    *rbac.Authorizer
	cluster  *kubeAPI
	plugin   *countingAgones
	mgr      *fleet.Manager
	conns    *fleet.ConnectionStore
	river    *river.Client[pgx.Tx]
	jobDone  <-chan *river.Event
	tenantA  int64
	a1       int64
	ownerID  int64
	policy   netguard.Policy
	cidrs    []string
	allPorts []uint16
}

func newAgonesWorld(t *testing.T, o agonesWorldOptions) *agonesWorld {
	t.Helper()
	dir := agonesPluginDir(t)
	_, err := sharedPostgres()
	require.NoError(t, err)
	guardNothingLeft(t)
	_, raw := startSerialDB(t)
	ctx := context.Background()
	w := &agonesWorld{t: t, raw: raw}
	w.cluster = newKubeAPI(t, o.tokens...)

	cfg, err := pgxpool.ParseConfig(raw.Config().ConnString())
	require.NoError(t, err)
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	w.app, err = pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(w.app.Close)
	w.pool = db.NewPool(w.app)

	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('tenant-a') RETURNING id`).Scan(&w.tenantA))
	w.a1 = createLeaderboardProject(t, raw, w.tenantA, "a1")
	for _, f := range []string{"dedicated_servers", "fleet_plugin_backend", "fleet_connections"} {
		_, err := raw.Exec(ctx, `INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES ($1, $2, true)`, w.tenantA, f)
		require.NoError(t, err)
	}
	w.authz, err = rbac.NewAuthorizer(w.pool)
	require.NoError(t, err)
	t.Cleanup(w.authz.Close)

	w.cidrs = o.allowed
	if w.cidrs == nil {
		w.cidrs = []string{"127.0.0.0/8"}
	}
	w.allPorts = append([]uint16{w.cluster.port()}, o.ports...)
	var prefixes []netip.Prefix
	for _, c := range w.cidrs {
		prefixes = append(prefixes, netip.MustParsePrefix(c))
	}
	w.policy = netguard.Policy{Allowed: prefixes, Ports: w.allPorts}

	backends, err := fleetbuild.NewBackends(fleetbuild.Config{
		PluginDir: dir, ProjectPlugins: []string{"agones"},
		AllowedCIDRs: w.cidrs, AllowedPorts: w.allPorts,
		ClientCacheSize: 16, ClientIdleTTL: time.Minute,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backends.Close() })
	sup, ok := backends.Project["plugin:agones"].(*fleetplugin.Supervisor)
	require.True(t, ok, "the project plugin is a supervisor")
	w.plugin = &countingAgones{Supervisor: sup}
	plugins := map[string]fleet.Backend{"plugin:agones": w.plugin}

	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	cipher, err := secretseal.NewDataCipher(key)
	require.NoError(t, err)
	w.conns, err = fleet.NewConnectionStore(w.pool, cipher)
	require.NoError(t, err)
	admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{
		Plugins: plugins, Grants: w.authz, MaxPerProject: 5, TestsPerMinute: o.testsPerMinute,
		TestTimeout: 20 * time.Second, Policy: w.policy, Resolver: o.resolver,
	})
	store := fleet.NewPostgresStore(w.pool)
	store.Grants = w.authz
	fleets := fleet.NewPostgresFleetStore(w.pool, cipher)
	fleets.Grants = w.authz
	w.mgr = fleet.NewManager(store, fleets, nil, fleet.ManagerOptions{
		Grants: w.authz, MaxCapacity: 5, ProjectBackends: plugins, Connections: w.conns, ConnectionAdmin: admin,
		ConnectionCallTimeout: 20 * time.Second,
	})
	release := fleet.NewOperatorRelease(w.pool, w.mgr, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 1, CandidatesMax: 1000})

	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	reg := prometheus.NewRegistry()
	w.srv = httptest.NewServer(httpapi.NewRouter(httpapi.Deps{
		Version: "v1", Commit: "test",
		Pool: w.pool, RBAC: w.authz, Cache: memory.New(), Mailer: noopMailer,
		Limiter:              ratelimit.NewCacheLimiter(memory.New()),
		Registry:             reg,
		Metrics:              observability.NewMetrics(reg),
		ManagementAPIEnabled: true, ManagementTokenRatePerSecond: 1000, ManagementTokenBurst: 1000,
		EmailVerifySigningKey: []byte(testEmailVerifySigningKey), ControlPanelCSRFKey: []byte(testCSRFKey),
		ControlPanel: controlpanel.Config{
			Mount: true, MailFrom: "noreply@test", FleetEnabled: true, FleetProjectPlugins: []string{"agones"}, ManagementAPIEnabled: true,
		},
		Fleet: w.mgr, FleetOperatorRelease: release,
	}))
	t.Cleanup(w.srv.Close)

	w.startRiver(jobs.FleetConnectionOptions{
		Grants: w.authz, Connections: admin, Budget: 45 * time.Second, StopsPerRun: 20, ProbesPerRun: 20, Workers: 4,
		CallTimeout: 20 * time.Second, ProbeAge: time.Millisecond, FailureMemory: time.Hour,
	})
	return w
}

// leftoverGoroutines is how many more goroutines than at the start of a
// world may still run after all its cleanups. The world itself leaves none;
// the margin is for a goroutine that the runtime or a library starts once
// for the whole test process during the first world.
const leftoverGoroutines = 2

// guardNothingLeft fails a serial test when, after all its other cleanups,
// a plugin process of the test still runs, or more goroutines run than at
// the call plus leftoverGoroutines. Call it before the world starts, so its
// cleanup runs last. It waits at most five seconds for both to end.
func guardNothingLeft(t *testing.T) {
	t.Helper()
	before := runtime.NumGoroutine()
	t.Cleanup(func() {
		var plugins []string
		n := 0
		for range 50 {
			plugins, n = pluginProcesses(t), runtime.NumGoroutine()
			if len(plugins) == 0 && n <= before+leftoverGoroutines {
				return
			}
			<-time.After(100 * time.Millisecond)
		}
		var stacks bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
		t.Errorf("the world left plugin processes %v and %d goroutines (%d at the start):\n%s", plugins, n, before, stacks.String())
	})
}

// pluginProcesses lists the fleet plugin processes that the test process
// started and that still run.
func pluginProcesses(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,comm=").Output()
	require.NoError(t, err)
	me := strconv.Itoa(os.Getpid())
	var found []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[1] == me && strings.Contains(f[2], "ggscale-fleet") {
			found = append(found, f[0]+" "+f[2])
		}
	}
	return found
}

// startRiver runs the fleet cleanup job in River, as the server does.
func (w *agonesWorld) startRiver(o jobs.FleetConnectionOptions) {
	w.t.Helper()
	workers := river.NewWorkers()
	river.AddWorker(workers, jobs.NewFleetCleanupWorker(w.pool, w.mgr, 0, o))
	client, err := river.NewClient(riverpgxv5.New(w.app), &river.Config{
		TestOnly: true, Workers: workers,
		Queues: map[string]river.QueueConfig{jobs.FleetCleanupQueue: {MaxWorkers: 1}},
	})
	require.NoError(w.t, err)
	events, cancel := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	w.t.Cleanup(cancel)
	require.NoError(w.t, client.Start(context.Background()))
	w.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = client.Stop(ctx)
	})
	w.river, w.jobDone = client, events
}

// runCleanup inserts one fleet cleanup job and waits for its end. It returns
// the errors that River stored for the job.
func (w *agonesWorld) runCleanup() []string {
	w.t.Helper()
	res, err := w.river.Insert(context.Background(), jobs.FleetCleanupArgs{}, nil)
	require.NoError(w.t, err)
	deadline := time.After(90 * time.Second)
	for {
		select {
		case ev := <-w.jobDone:
			if ev.Job.ID != res.Job.ID {
				continue
			}
			var out []string
			for _, e := range ev.Job.Errors {
				out = append(out, e.Error)
			}
			return out
		case <-deadline:
			w.t.Fatal("the fleet cleanup job did not end")
			return nil
		}
	}
}

// member signs in a new member of tenant A with the role, and with the
// fleet operator role when operator is set.
func (w *agonesWorld) member(email, role string, operator bool) (*http.Client, string, int64) {
	w.t.Helper()
	id := createVerifiedUser(w.t, w.raw, email)
	addMembership(w.t, w.raw, w.authz, id, w.tenantA, role)
	if operator {
		require.NoError(w.t, w.authz.AddControlPanelRole(id, w.tenantA, rbac.RoleFleetOperator))
	}
	c, csrf := loginAsAdmin(w.t, w.srv, w.raw, id, email)
	return c, csrf, id
}

// owner signs in the owner of tenant A.
func (w *agonesWorld) owner() (*http.Client, string) {
	w.t.Helper()
	c, csrf, id := w.member("owner-a@example.com", "owner", false)
	w.ownerID = id
	return c, csrf
}

// token adds a management token of project a1 with the scopes, made by the
// user creator.
func (w *agonesWorld) token(creator int64, scopes ...string) string {
	w.t.Helper()
	value := fmt.Sprintf("ggm_test_%d_%s", creator, strings.Join(scopes, "_"))
	sum := sha256.Sum256([]byte(value))
	w.exec(`INSERT INTO management_tokens (tenant_id, project_id, created_by_user_id, label, token_hash, token_hint, scopes, expires_at)
		VALUES ($1, $2, $3, 'test', $4, 'hint', $5, now() + interval '1 hour')`, w.tenantA, w.a1, creator, sum[:], scopes)
	return value
}

// allScopes are the scopes of the fleet and connection routes.
var allScopes = []string{
	managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetConnectionsTest, managementtoken.ScopeFleetRead,
	managementtoken.ScopeFleetWrite, managementtoken.ScopeAllocationsWrite,
}

func (w *agonesWorld) exec(sql string, args ...any) {
	w.t.Helper()
	_, err := w.raw.Exec(context.Background(), sql, args...)
	require.NoError(w.t, err)
}

func (w *agonesWorld) scalar(sql string, args ...any) int64 {
	w.t.Helper()
	var n int64
	require.NoError(w.t, w.raw.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func (w *agonesWorld) text(sql string, args ...any) string {
	w.t.Helper()
	var s string
	require.NoError(w.t, w.raw.QueryRow(context.Background(), sql, args...).Scan(&s))
	return s
}

// connectionsURL is the path of a connection route of a1, rest included.
func (w *agonesWorld) connectionsURL(rest string) string {
	return w.srv.URL + pathControlPanel + "/tenants/" + idString(w.tenantA) + "/projects/" + idString(w.a1) + "/fleets/connections" + rest
}

// agonesForm is the create form of a connection of a1 to url with token.
func (w *agonesWorld) agonesForm(csrf, name, apiURL, token string) url.Values {
	return url.Values{
		"_csrf": {csrf}, "plugin": {"agones"}, "name": {name},
		"setting_api_url": {apiURL}, "setting_namespace": {"tenant-ns"},
		"setting_ca_certificate": {w.cluster.caPEM()}, "secret_service_account_token": {token},
	}
}

// agonesChange is the change form of a connection of version with the
// settings of the cluster and no typed secret.
func (w *agonesWorld) agonesChange(csrf string, version int64, name string) url.Values {
	return url.Values{
		"_csrf": {csrf}, "version": {idString(version)}, "name": {name},
		"setting_api_url": {w.cluster.srv.URL}, "setting_namespace": {"tenant-ns"},
		"setting_ca_certificate": {w.cluster.caPEM()},
	}
}

// connectionID is the id of the live connection of a1 with the name.
func (w *agonesWorld) connectionID(name string) int64 {
	w.t.Helper()
	return w.scalar(`SELECT id FROM fleet_connections WHERE project_id = $1 AND name = $2 AND deleted_at IS NULL`, w.a1, name)
}

// fleetOn adds a live fleet of a1 on the connection.
func (w *agonesWorld) fleetOn(name string, connID int64) int64 {
	w.t.Helper()
	return w.scalar(`INSERT INTO fleets (tenant_id, project_id, name, backend, config, connection_id)
		VALUES ($1, $2, $3, 'plugin:agones', '{"fleet_name":"arena"}', $4) RETURNING id`, w.tenantA, w.a1, name, connID)
}

// exchange is one HTTP answer as the test saw it: the status, every header
// and the body.
type exchange struct {
	label  string
	status int
	header string
	body   string
}

func (e exchange) String() string { return e.label + "\n" + e.header + "\n" + e.body }

// recorder keeps each answer of the test.
type recorder struct {
	mu   sync.Mutex
	seen []exchange
}

func (r *recorder) add(label string, resp *http.Response, body string) exchange {
	var keys []string
	for k := range resp.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		for _, v := range resp.Header[k] {
			b.WriteString(k + ": " + v + "\n")
		}
	}
	e := exchange{label: label, status: resp.StatusCode, header: b.String(), body: body}
	r.mu.Lock()
	r.seen = append(r.seen, e)
	r.mu.Unlock()
	return e
}

// all returns the text of each answer and the count of their bytes.
func (r *recorder) all() (string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, e := range r.seen {
		b.WriteString(e.String())
		b.WriteString("\n")
	}
	return b.String(), b.Len()
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

// do sends one request with the client and records the answer, and the page
// of a redirect inside the server.
func (r *recorder) do(t *testing.T, c *http.Client, label string, req *http.Request) exchange {
	t.Helper()
	resp, err := c.Do(req)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	e := r.add(label, resp, string(raw))
	loc := resp.Header.Get("Location")
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && strings.HasPrefix(loc, "/") {
		base := req.URL.Scheme + "://" + req.URL.Host
		next, err := http.NewRequest(http.MethodGet, base+loc, nil)
		require.NoError(t, err)
		r.do(t, c, label+" (redirect)", next)
	}
	return e
}

func (r *recorder) get(t *testing.T, c *http.Client, label, rawURL string) exchange {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	return r.do(t, c, label, req)
}

func (r *recorder) post(t *testing.T, c *http.Client, label, rawURL string, form url.Values) exchange {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, rawURL, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r.do(t, c, label, req)
}

// api sends one management API request with the token and records it.
func (r *recorder) api(t *testing.T, w *agonesWorld, label, token, method, path, body string) exchange {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, w.srv.URL+path, rd)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return r.do(t, noRedirectHTTPClient(), label, req)
}

func noRedirectHTTPClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// tableText is the text of the rows of one table, as JSON.
type tableText struct {
	rows int
	text string
}

// dumpTables returns the rows of each table of the public schema as JSON
// text, read as the owner role, which row security does not limit. The
// credentials column of fleet_connections is left out and returned alone.
func (w *agonesWorld) dumpTables() (tables map[string]tableText, credentials tableText) {
	w.t.Helper()
	ctx := context.Background()
	rows, err := w.raw.Query(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`)
	require.NoError(w.t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(w.t, err)
	tables = map[string]tableText{}
	for _, name := range names {
		row := "to_jsonb(x)::text"
		if name == "fleet_connections" {
			row = "(to_jsonb(x) - 'credentials')::text"
		}
		var tt tableText
		require.NoError(w.t, w.raw.QueryRow(ctx, fmt.Sprintf(
			`SELECT count(*), coalesce(string_agg(%s, E'\n'), '') FROM public.%s x`, row, pgx.Identifier{name}.Sanitize())).Scan(&tt.rows, &tt.text))
		tables[name] = tt
	}
	require.NoError(w.t, w.raw.QueryRow(ctx,
		`SELECT count(*), coalesce(string_agg(credentials::text, E'\n'), '') FROM fleet_connections`).Scan(&credentials.rows, &credentials.text))
	return tables, credentials
}
