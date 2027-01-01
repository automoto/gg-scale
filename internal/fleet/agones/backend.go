// Package agones implements a fleet.Backend backed by an Agones-controlled
// Kubernetes cluster. Game servers are managed as Agones GameServer CRDs;
// allocation goes through the GameServerAllocation CR (single-cluster
// path — multi-cluster allocator-service support is a follow-on).
//
// Only the plugin binary ggscale-fleet-agones uses this package. The server
// binary must not link it.
package agones

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	agonesclientset "agones.dev/agones/pkg/client/clientset/versioned"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/automoto/gg-scale/internal/fleet"
)

// API narrows the Agones clientset surface to the operations this backend
// actually performs. Real callers pass an *agonesclientset.Clientset
// wrapped by clientsetAdapter; tests inject a fake.
type API interface {
	CreateGameServerAllocation(ctx context.Context, namespace string, gsa *allocationv1.GameServerAllocation) (*allocationv1.GameServerAllocation, error)
	DeleteGameServer(ctx context.Context, namespace, name string, opts metav1.DeleteOptions) error
	GetGameServer(ctx context.Context, namespace, name string) (*agonesv1.GameServer, error)
	WatchGameServer(ctx context.Context, namespace, name string) (<-chan GameServerEvent, error)
	Ping(ctx context.Context) error
}

// GameServerEvent is the per-resource update the watch implementation
// surfaces. Err is non-nil only on terminal watch failure.
type GameServerEvent struct {
	State agonesv1.GameServerState
	Err   error
}

// Config carries the host-wide agones knobs. Per-template values (Agones
// Fleet name and selector labels) come in through AllocationRequest.Config
// on each Allocate. The API field is set by NewFromConfig (production) or
// by tests directly.
type Config struct {
	API       API
	Namespace string
	// ProjectIsolation pins every allocation to Namespace and adds the
	// ProjectLabel selector with the project id of the request. The
	// operator labels the GameServer template of each Agones Fleet.
	ProjectIsolation bool
	// NoPlatform is a plugin without a platform cluster: it serves only
	// calls with a project connection, and API and Namespace are not used.
	NoPlatform bool
	// ClientCacheSize and ClientIdleTTL bound the cache of connection
	// clients. Zero is the default.
	ClientCacheSize int
	ClientIdleTTL   time.Duration
}

// ProjectLabel is the GameServer label that ties a server to a Game
// Project when ProjectIsolation is on. Only the server sets it.
const ProjectLabel = "ggscale.dev/project"

// Backend allocates Agones GameServers.
type Backend struct {
	cfg      Config
	conns    *clientCache
	callTime time.Duration
}

// New builds a Backend, validating that the operator supplied enough
// host-level config (API client + default namespace).
func New(cfg Config) (*Backend, error) {
	if !cfg.NoPlatform && cfg.API == nil {
		return nil, errors.New("agones: API is required")
	}
	if !cfg.NoPlatform && cfg.Namespace == "" {
		return nil, errors.New("agones: Namespace is required")
	}
	if cfg.ClientCacheSize < 0 || cfg.ClientIdleTTL < 0 {
		return nil, errors.New("agones: the client cache limits must not be negative")
	}
	if cfg.ClientCacheSize == 0 {
		cfg.ClientCacheSize = DefaultClientCacheSize
	}
	if cfg.ClientIdleTTL == 0 {
		cfg.ClientIdleTTL = DefaultClientIdleTTL
	}
	if cfg.NoPlatform {
		cfg.API, cfg.Namespace = nil, ""
	}
	return &Backend{cfg: cfg, conns: newClientCache(cfg.ClientCacheSize, cfg.ClientIdleTTL), callTime: maxCallTime}, nil
}

// maxCallTime is the total time limit of one connection call that is not a
// watch. It is the largest call time limit of the host
// (FLEET_CONNECTION_CALL_TIMEOUT); the shorter of it and the deadline of the
// caller wins. The Kubernetes client waits on the context between its tries
// after a Retry-After answer, so the limit ends those tries too.
const maxCallTime = 2 * time.Minute

// ErrNoPlatform is a call without a project connection to a plugin that
// runs without a platform cluster (GGSCALE_PLATFORM_DEFAULT=false).
var ErrNoPlatform = fmt.Errorf("agones: this plugin has no platform cluster, so it serves only calls with a project connection: %w", fleet.ErrNoPlatformDefault)

// errOtherProject is a connection that is not of the tenant and project of
// the request.
var errOtherProject = fmt.Errorf("agones: the connection is not of the project of the request: %w", fleet.ErrConnectionPlugin)

// errOtherNamespace is a server reference in another namespace than the
// namespace of the connection.
var errOtherNamespace = fmt.Errorf("agones: the server reference names another namespace than the connection: %w", fleet.ErrConnectionPlugin)

// target is the cluster of one call: the platform cluster (conn nil) or the
// cluster of a project connection.
type target struct {
	api       API
	namespace string
	conn      *fleet.Connection
	// done ends when the client of the connection is closed; nil for the
	// platform cluster.
	done context.Context
}

// targetFor returns the cluster of a call that is not a watch, its context
// and the function that ends its use. On a connection the context has the
// total time limit of a call, and it ends when the client is closed (a
// newer version or a forget), so no call goes on with replaced credentials.
func (b *Backend) targetFor(ctx context.Context, conn *fleet.Connection) (context.Context, target, func(), error) {
	t, release, err := b.target(conn, b.conns.acquire)
	if err != nil || conn == nil {
		return ctx, t, release, err
	}
	ctx, end := b.callContext(ctx, t.done)
	return ctx, t, func() {
		end()
		release()
	}, nil
}

// callContext is ctx with the total time limit of a call, ended also when
// done ends. end releases it.
func (b *Backend) callContext(ctx, done context.Context) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(ctx, b.callTime)
	stop := context.AfterFunc(done, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// target returns the cluster of a call and the function that ends its use.
// A call with a connection never uses the platform values, and a call
// without one never uses a connection client.
func (b *Backend) target(conn *fleet.Connection, acquire func(*fleet.Connection) (*connClient, func(), error)) (target, func(), error) {
	if conn == nil {
		if b.cfg.NoPlatform {
			return target{}, nil, ErrNoPlatform
		}
		return target{api: b.cfg.API, namespace: b.cfg.Namespace}, func() {}, nil
	}
	c, release, err := acquire(conn)
	if err != nil {
		return target{}, nil, err
	}
	return target{api: c.api, namespace: c.namespace, conn: conn, done: c.ctx}, release, nil
}

// fail is the error of a failed Kubernetes call: the platform keeps the
// error text and the detail (a server name), a connection gets a fixed
// error without either.
func (t target) fail(op, detail string, err error) error {
	if t.conn != nil {
		return connError(op, err)
	}
	if detail == "" {
		return fmt.Errorf("agones: %s: %w", op, err)
	}
	return fmt.Errorf("agones: %s %s: %w", op, detail, err)
}

// answerErr is an error about an answer of the cluster. On a connection the
// text of the answer is left out.
func (t target) answerErr(platformErr error, op, reason string) error {
	if t.conn != nil {
		return fmt.Errorf("agones: %s: %s: %w", op, reason, fleet.ErrConnectionPlugin)
	}
	return platformErr
}

// ref returns the namespace and name of a server reference. On a
// connection it is always the namespace of the connection.
func (b *Backend) ref(t target, backendRef string) (string, string, error) {
	if t.conn == nil {
		ns, name := b.splitBackendRef(backendRef)
		return ns, name, nil
	}
	ns, name, ok := strings.Cut(backendRef, "/")
	if !ok {
		return t.namespace, backendRef, nil
	}
	if ns != t.namespace {
		return "", "", errOtherNamespace
	}
	return ns, name, nil
}

// NewFromKubeconfig is the production entry point. An empty kubeconfigPath
// loads in-cluster config (server pods get a ServiceAccount mount); any
// other value is treated as a path on disk.
func NewFromKubeconfig(cfg Config, kubeconfigPath string) (*Backend, error) {
	rcfg, err := loadRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	cs, err := agonesclientset.NewForConfig(rcfg)
	if err != nil {
		return nil, fmt.Errorf("agones: clientset: %w", err)
	}
	cfg.API = clientsetAdapter{cs}
	return New(cfg)
}

// NewFromEnvVars builds a Backend from a ServiceAccount bearer token and a
// base64-encoded PEM CA cert. Used when ggscale-server runs outside the
// cluster (e.g. as a Dokku app) and can't reach an in-cluster config or a
// kubeconfig file.
func NewFromEnvVars(cfg Config, apiURL, saToken, caCertB64 string) (*Backend, error) {
	rcfg, err := restConfigFromEnvVars(apiURL, saToken, caCertB64)
	if err != nil {
		return nil, err
	}
	cs, err := agonesclientset.NewForConfig(rcfg)
	if err != nil {
		return nil, fmt.Errorf("agones: clientset: %w", err)
	}
	cfg.API = clientsetAdapter{cs}
	return New(cfg)
}

func restConfigFromEnvVars(apiURL, saToken, caCertB64 string) (*rest.Config, error) {
	if apiURL == "" {
		return nil, errors.New("agones: K3S_API_URL is required")
	}
	// The error never shows the value: a URL can hold a user and a password.
	u, err := url.Parse(apiURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("agones: K3S_API_URL is not a valid URL: it needs a scheme and a host, for example https://k3s.example.com:6443")
	}
	if u.User != nil {
		return nil, errors.New("agones: K3S_API_URL must not hold a user or a password: put the token in K3S_SA_TOKEN")
	}
	if saToken == "" {
		return nil, errors.New("agones: K3S_SA_TOKEN is required")
	}
	if caCertB64 == "" {
		return nil, errors.New("agones: K3S_CA_CERT_B64 is required")
	}
	caPEM, err := base64.StdEncoding.DecodeString(strings.TrimSpace(caCertB64))
	if err != nil {
		return nil, fmt.Errorf("agones: K3S_CA_CERT_B64 base64 decode: %w", err)
	}
	if len(caPEM) == 0 {
		return nil, errors.New("agones: K3S_CA_CERT_B64 decoded to empty bytes")
	}
	return &rest.Config{
		Host:            apiURL,
		BearerToken:     saToken,
		TLSClientConfig: rest.TLSClientConfig{CAData: caPEM},
	}, nil
}

// Name is the backend name of the Agones plugin. The server stores the name
// of its plugin supervisor on each row, which is the same value.
func (b *Backend) Name() string { return fleet.AgonesBackend }

// Template carries the per-allocation knobs the agones backend reads off
// AllocationRequest.Config: the Agones Fleet to allocate from, optional
// namespace override, and any additional selector labels.
type Template struct {
	Namespace      string
	FleetName      string
	SelectorLabels map[string]string
}

// TemplateFromConfig parses AllocationRequest.Config keys into a Template
// and merges any "selector.<k>=v" entries into SelectorLabels.
func TemplateFromConfig(cfg map[string]string) Template {
	t := Template{
		Namespace:      cfg["namespace"],
		FleetName:      cfg["fleet_name"],
		SelectorLabels: map[string]string{},
	}
	for k, v := range cfg {
		if rest, ok := strings.CutPrefix(k, "selector."); ok && rest != "" {
			t.SelectorLabels[rest] = v
		}
	}
	if t.FleetName != "" {
		t.SelectorLabels["agones.dev/fleet"] = t.FleetName
	}
	return t
}

// Allocate creates a GameServerAllocation CR and reads the synchronous
// Status the Agones controller writes back. UnAllocated (no ready server) is
// fleet.ErrCapacity. Contention is an error that the manager tries again.
func (b *Backend) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	if conn != nil && (conn.TenantID != req.TenantID || conn.ProjectID != req.ProjectID) {
		return nil, errOtherProject
	}
	ctx, t, release, err := b.targetFor(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer release()
	namespace, selector, labels, err := b.allocationSpec(t, req)
	if err != nil {
		return nil, err
	}
	gsa := &allocationv1.GameServerAllocation{
		Spec: allocationv1.GameServerAllocationSpec{
			MetaPatch: allocationv1.MetaPatch{Labels: labels},
			Selectors: []allocationv1.GameServerSelector{
				{
					LabelSelector: metav1.LabelSelector{MatchLabels: selector},
				},
			},
		},
	}
	result, err := t.api.CreateGameServerAllocation(ctx, namespace, gsa)
	if err != nil {
		return nil, t.fail("allocate", "", err)
	}
	if result.Status.State == allocationv1.GameServerAllocationUnAllocated {
		return nil, fmt.Errorf("agones: allocate state=%s: %w", allocationv1.GameServerAllocationUnAllocated, fleet.ErrCapacity)
	}
	if result.Status.State != allocationv1.GameServerAllocationAllocated {
		return nil, t.answerErr(fmt.Errorf("agones: allocate state=%s gs=%q", result.Status.State, result.Status.GameServerName),
			"allocate", "the allocation has an unknown state")
	}
	// The host stores the server reference and gives the address to
	// players, and the name goes into the next request: on a connection
	// each value of the answer is checked first.
	if t.conn != nil && !validAllocation(result.Status) {
		return nil, badAnswer("allocate")
	}
	port := int32(0)
	if len(result.Status.Ports) > 0 {
		port = result.Status.Ports[0].Port
	}
	if result.Status.Address == "" || port == 0 {
		return nil, t.answerErr(fmt.Errorf("agones: allocated gs %q has no address/port", result.Status.GameServerName),
			"allocate", "the allocated game server has no address or port")
	}
	// The allocation Status doesn't carry the port protocol. Read it
	// off the GameServer Spec so the matchmaker response can include a
	// protocol_hint. A GetGameServer call hits the informer cache in-
	// cluster and adds a few milliseconds; on failure we log via the
	// returned error and leave Protocol empty rather than fail the
	// allocation — protocol_hint is observability, not a hard contract.
	protocol := ""
	if gs, getErr := t.api.GetGameServer(ctx, namespace, result.Status.GameServerName); getErr == nil && gs != nil && gs.Spec.Ports != nil && len(gs.Spec.Ports) > 0 {
		protocol = strings.ToLower(string(gs.Spec.Ports[0].Protocol))
	}
	if t.conn != nil && protocol != "" && !slices.Contains(knownProtocols, protocol) {
		return nil, badAnswer("allocate")
	}
	return &fleet.Allocation{
		BackendRef: namespace + "/" + result.Status.GameServerName,
		Address:    net.JoinHostPort(result.Status.Address, strconv.Itoa(int(port))),
		Protocol:   protocol,
		Status:     fleet.StatusReady,
	}, nil
}

// knownProtocols are the port protocols of Agones, lower-cased.
var knownProtocols = []string{"udp", "tcp", "tcpudp"}

// badAnswer is the error of an answer of a connection's cluster with a value
// that is not valid. Nothing of the value is in the error.
func badAnswer(op string) error {
	return fmt.Errorf("agones: %s: the answer of the cluster has a game server value that is not valid: %w", op, fleet.ErrConnectionPlugin)
}

// validAllocation reports whether the server name, the address and each
// port of an allocation answer are valid.
func validAllocation(s allocationv1.GameServerAllocationStatus) bool {
	if !validServerName(s.GameServerName) || !validHost(s.Address) {
		return false
	}
	for _, p := range s.Ports {
		if !validPort(p.Port) {
			return false
		}
	}
	return true
}

// validServerName reports whether name is a Kubernetes object name: a
// DNS-1123 subdomain, so it has no "/" and no "..".
func validServerName(name string) bool {
	return len(validation.IsDNS1123Subdomain(name)) == 0
}

// validHost reports whether host is an IP address without a zone, or a DNS
// name of at most 253 bytes whose labels are DNS-1123 labels in any case.
func validHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	if host == "" || len(host) > validation.DNS1123SubdomainMaxLength {
		return false
	}
	for label := range strings.SplitSeq(strings.ToLower(host), ".") {
		if len(validation.IsDNS1123Label(label)) > 0 {
			return false
		}
	}
	return true
}

// validPort reports whether p is a port number. Any port from 1 to 65535 is
// allowed: an operator setting for the allowed ports is planned on the host
// side, not in the plugin.
func validPort(p int32) bool {
	return p >= 1 && p <= 65535
}

// allocationSpec returns the namespace, the selector and the labels of a new
// allocation.
//
// On the platform cluster: the fleet config can name the namespace unless
// ProjectIsolation is on, which also selects by the project label.
//
// On a connection: the namespace of the connection only, the fleet config
// cannot name it or a selector key of the server (ggscale.dev/*; the host
// refuses such a config at start too), and the allocated server gets the
// connection and project labels, set last.
func (b *Backend) allocationSpec(t target, req fleet.AllocationRequest) (string, map[string]string, map[string]string, error) {
	tmpl := TemplateFromConfig(req.Config)
	if t.conn != nil {
		selector := selectorWithRegion(withoutServerKeys(tmpl.SelectorLabels), req.Region)
		labels := make(map[string]string, len(req.Labels)+2)
		maps.Copy(labels, req.Labels)
		labels[ConnectionLabel] = strconv.FormatInt(t.conn.ID, 10)
		labels[ProjectLabel] = strconv.FormatInt(t.conn.ProjectID, 10)
		return t.namespace, selector, labels, nil
	}
	selector := selectorWithRegion(tmpl.SelectorLabels, req.Region)
	if b.cfg.ProjectIsolation {
		if req.ProjectID <= 0 {
			return "", nil, nil, errors.New("agones: project isolation needs the project id of the allocation")
		}
		// Set last, so a stored selector of an old row cannot change it.
		selector[ProjectLabel] = strconv.FormatInt(req.ProjectID, 10)
	}
	return b.resolveNamespace(tmpl.Namespace), selector, req.Labels, nil
}

// serverKeyPrefix is the prefix of the label keys that only the server sets.
const serverKeyPrefix = "ggscale.dev/"

// withoutServerKeys returns the selector labels without a key that only the
// server sets.
func withoutServerKeys(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		if !strings.HasPrefix(k, serverKeyPrefix) {
			out[k] = v
		}
	}
	return out
}

// splitBackendRef parses "<namespace>/<gsName>" produced by Allocate. Older
// allocations from before this format are routed to b.cfg.Namespace as a
// fallback (the format change is backwards-compatible at read time).
func (b *Backend) splitBackendRef(ref string) (ns, name string) {
	if i := strings.IndexByte(ref, '/'); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	return b.cfg.Namespace, ref
}

// resolveNamespace returns the namespace of a new allocation or a cleanup.
// With ProjectIsolation on it is always the server namespace, also for an
// old fleet row that stored a namespace.
func (b *Backend) resolveNamespace(tmplNamespace string) string {
	if tmplNamespace != "" && !b.cfg.ProjectIsolation {
		return tmplNamespace
	}
	return b.cfg.Namespace
}

// Deallocate deletes the GameServer CR; Agones reaps the underlying pod.
// A "not found" delete is treated as success (idempotent shutdown). An empty
// ref (a row that stayed pending) names no GameServer, so there is nothing
// to delete.
func (b *Backend) Deallocate(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, backendRef string) error {
	ctx, t, release, err := b.targetFor(ctx, conn)
	if err != nil {
		return err
	}
	defer release()
	namespace, name, err := b.ref(t, backendRef)
	if err != nil {
		return err
	}
	if name == "" {
		return nil
	}
	if err := t.api.DeleteGameServer(ctx, namespace, name, metav1.DeleteOptions{}); err != nil {
		// The status comes from the Kubernetes status in the answer body,
		// which a tenant's cluster writes. So that cluster can make a stop
		// read as "already gone", but only for its own servers, as a real
		// 404 does.
		if apierrors.IsNotFound(err) {
			return nil
		}
		return t.fail("delete gs", strconv.Quote(name), err)
	}
	return nil
}

// Status maps the current GameServer CR state into the fleet lifecycle.
// It returns only a mapped state: no name, address or port of the answer.
func (b *Backend) Status(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, backendRef string) (fleet.Status, error) {
	ctx, t, release, err := b.targetFor(ctx, conn)
	if err != nil {
		return fleet.StatusFailed, err
	}
	defer release()
	namespace, name, err := b.ref(t, backendRef)
	if err != nil {
		return fleet.StatusFailed, err
	}
	gs, err := t.api.GetGameServer(ctx, namespace, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fleet.StatusShutdown, nil
		}
		return fleet.StatusFailed, t.fail("get gs", strconv.Quote(name), err)
	}
	return translateState(gs.Status.State), nil
}

// errWatchEnded is the last update of a watch stream of a connection that
// the cluster ended with an error. The text of the cluster is left out.
var errWatchEnded = fmt.Errorf("agones: the watch of the game server ended with an error: %w", fleet.ErrConnectionPlugin)

// Watch consumes the API-supplied event stream and surfaces fleet
// StatusUpdates. The channel closes when the source closes or ctx is
// cancelled. On a connection the stream also ends when the client of the
// connection is closed: a newer version or ForgetConnection.
//
// A watch has no total time limit of the plugin. On a connection the
// context of the host ends it, the body cap (maxListBytes) bounds the bytes
// of the whole stream, and the close of its client ends it. A watch of a
// version older than the cached client is refused. Each update is only a
// mapped state: no name, address or port of the answer.
func (b *Backend) Watch(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, backendRef string) (<-chan fleet.StatusUpdate, error) {
	t, release, err := b.target(conn, b.conns.acquireWatch)
	if err != nil {
		return nil, err
	}
	namespace, name, err := b.ref(t, backendRef)
	if err != nil {
		release()
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := func() bool { return false }
	if t.done != nil {
		stop = context.AfterFunc(t.done, cancel)
	}
	src, err := t.api.WatchGameServer(ctx, namespace, name)
	if err != nil {
		stop()
		cancel()
		release()
		return nil, t.fail("watch gs", strconv.Quote(name), err)
	}
	out := make(chan fleet.StatusUpdate, 4)
	go func() {
		defer release()
		defer cancel()
		defer stop()
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-src:
				if !ok {
					return
				}
				if ev.Err != nil {
					upd := fleet.StatusUpdate{Status: fleet.StatusFailed, Err: ev.Err}
					if t.conn != nil {
						upd.Err = errWatchEnded
					}
					select {
					case out <- upd:
					case <-ctx.Done():
					}
					return
				}
				select {
				case out <- fleet.StatusUpdate{Status: translateState(ev.State)}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

// HealthCheck verifies the agones API server is reachable.
func (b *Backend) HealthCheck(ctx context.Context, conn *fleet.Connection) error {
	ctx, t, release, err := b.targetFor(ctx, conn)
	if err != nil {
		return err
	}
	defer release()
	if err := t.api.Ping(ctx); err != nil {
		if t.conn != nil {
			return connError("health check", err)
		}
		return err
	}
	return nil
}

func selectorWithRegion(labels map[string]string, region string) map[string]string {
	out := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		out[k] = v
	}
	if region != "" {
		out["ggscale.region"] = region
	}
	return out
}

func translateState(s agonesv1.GameServerState) fleet.Status {
	switch s {
	case agonesv1.GameServerStateReady:
		return fleet.StatusReady
	case agonesv1.GameServerStateAllocated:
		return fleet.StatusAllocated
	case agonesv1.GameServerStateShutdown:
		return fleet.StatusShutdown
	case agonesv1.GameServerStateError, agonesv1.GameServerStateUnhealthy:
		return fleet.StatusFailed
	default:
		return fleet.StatusAllocating
	}
}

func loadRESTConfig(kubeconfigPath string) (*rest.Config, error) {
	var inClusterErr error
	if kubeconfigPath == "" {
		c, err := rest.InClusterConfig()
		if err == nil {
			return c, nil
		}
		// Fall through — operator may run ggscale outside the cluster.
		inClusterErr = err
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfigPath != "" {
		rules.ExplicitPath = kubeconfigPath
	}
	cc, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err == nil {
		return cc, nil
	}
	if inClusterErr != nil && !errors.Is(inClusterErr, rest.ErrNotInCluster) {
		return nil, fmt.Errorf("agones: in-cluster config: %v; kubeconfig: %w", inClusterErr, err)
	}
	return nil, fmt.Errorf("agones: kubeconfig: %w", err)
}

// clientsetAdapter narrows the production Agones clientset to the API
// interface. WatchGameServer translates the k8s watch.Interface event
// stream into our own GameServerEvent type so the Backend doesn't depend
// on apimachinery types.
type clientsetAdapter struct {
	cs *agonesclientset.Clientset
}

func (a clientsetAdapter) CreateGameServerAllocation(ctx context.Context, ns string, gsa *allocationv1.GameServerAllocation) (*allocationv1.GameServerAllocation, error) {
	return a.cs.AllocationV1().GameServerAllocations(ns).Create(ctx, gsa, metav1.CreateOptions{})
}

func (a clientsetAdapter) DeleteGameServer(ctx context.Context, ns, name string, opts metav1.DeleteOptions) error {
	return a.cs.AgonesV1().GameServers(ns).Delete(ctx, name, opts)
}

func (a clientsetAdapter) GetGameServer(ctx context.Context, ns, name string) (*agonesv1.GameServer, error) {
	return a.cs.AgonesV1().GameServers(ns).Get(ctx, name, metav1.GetOptions{})
}

func (a clientsetAdapter) WatchGameServer(ctx context.Context, ns, name string) (<-chan GameServerEvent, error) {
	// fields.OneTermEqualSelector escapes the value safely. Kubernetes
	// object names follow DNS-1123 so injection is implausible today,
	// but the typed selector costs nothing and is the idiomatic API.
	sel := fields.OneTermEqualSelector("metadata.name", name).String()
	w, err := a.cs.AgonesV1().GameServers(ns).Watch(ctx, metav1.ListOptions{FieldSelector: sel})
	if err != nil {
		return nil, err
	}
	out := make(chan GameServerEvent, 4)
	go func() {
		defer close(out)
		defer w.Stop()
		// send respects ctx so a slow / cancelled consumer doesn't
		// pin this goroutine forever on a full channel buffer.
		send := func(ev GameServerEvent) bool {
			select {
			case out <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-w.ResultChan():
				if !ok {
					return
				}
				gs, gsOK := ev.Object.(*agonesv1.GameServer)
				if !gsOK {
					if ev.Type == watch.Error {
						_ = send(GameServerEvent{Err: fmt.Errorf("agones: watch error: %v", ev.Object)})
						return
					}
					continue
				}
				if !send(GameServerEvent{State: gs.Status.State}) {
					return
				}
			}
		}
	}()
	return out, nil
}

// Ping asks the API server for its version. The request ends with ctx.
func (a clientsetAdapter) Ping(ctx context.Context) error {
	return a.cs.Discovery().RESTClient().Get().AbsPath("/version").Do(ctx).Error()
}

// lister is an API that can list game servers by a label selector.
type lister interface {
	ListGameServers(context.Context, string, string) (*agonesv1.GameServerList, error)
}

// CleanupResolution removes all servers tagged by an interrupted allocation.
// With ProjectIsolation on, it also selects by the ProjectLabel of projectID.
// On a connection it selects by the connection, project and resolution
// labels in the namespace of the connection.
func (b *Backend) CleanupResolution(ctx context.Context, conn *fleet.Connection, projectID int64, id string, config map[string]string) error {
	if conn != nil && conn.ProjectID != projectID {
		return errOtherProject
	}
	ctx, t, release, err := b.targetFor(ctx, conn)
	if err != nil {
		return err
	}
	defer release()
	api, ok := t.api.(lister)
	if !ok {
		return fleet.ErrUnsupported
	}
	namespace, selector, err := b.cleanupSelector(t, projectID, id, config)
	if err != nil {
		return err
	}
	servers, err := api.ListGameServers(ctx, namespace, selector)
	if err != nil {
		return t.cleanupErr("list gameservers", err)
	}
	for _, server := range servers.Items {
		if t.conn != nil && !validServerName(server.Name) {
			return badAnswer("list gameservers")
		}
		if err := t.api.DeleteGameServer(ctx, namespace, server.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return t.cleanupErr("delete gs", err)
		}
	}
	return nil
}

// cleanupErr keeps the platform error as it was and maps a connection
// error to a fixed one.
func (t target) cleanupErr(op string, err error) error {
	if t.conn != nil {
		return connError(op, err)
	}
	return err
}

// errBadResolution is a resolution id that is not a label value.
var errBadResolution = fmt.Errorf("agones: the resolution id is not a label value: %w", fleet.ErrConnectionPlugin)

// cleanupSelector returns the namespace and the label selector of the
// servers of one resolution.
func (b *Backend) cleanupSelector(t target, projectID int64, id string, config map[string]string) (string, string, error) {
	if t.conn != nil {
		sel, err := labels.ValidatedSelectorFromSet(labels.Set{
			ConnectionLabel:       strconv.FormatInt(t.conn.ID, 10),
			ProjectLabel:          strconv.FormatInt(t.conn.ProjectID, 10),
			fleet.ResolutionLabel: id,
		})
		if err != nil {
			return "", "", errBadResolution
		}
		return t.namespace, sel.String(), nil
	}
	selector := fleet.ResolutionLabel + "=" + id
	if b.cfg.ProjectIsolation {
		if projectID <= 0 {
			return "", "", errors.New("agones: project isolation needs the project id of the allocation")
		}
		selector += "," + ProjectLabel + "=" + strconv.FormatInt(projectID, 10)
	}
	return b.resolveNamespace(TemplateFromConfig(config).Namespace), selector, nil
}

// ListServers lists the labelled GameServers of the namespace. Without
// ProjectIsolation a fleet can name any namespace, so there is no such list.
// On a connection it lists the servers with the connection and project
// labels in the namespace of the connection.
func (b *Backend) ListServers(ctx context.Context, conn *fleet.Connection) ([]fleet.RunningServer, error) {
	ctx, t, release, err := b.targetFor(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer release()
	api, ok := t.api.(lister)
	if !ok || (t.conn == nil && !b.cfg.ProjectIsolation) {
		return nil, fleet.ErrUnsupported
	}
	selector := fleet.ResolutionLabel
	if t.conn != nil {
		selector = fmt.Sprintf("%s=%d,%s=%d,%s", ConnectionLabel, t.conn.ID, ProjectLabel, t.conn.ProjectID, fleet.ResolutionLabel)
	}
	list, err := api.ListGameServers(ctx, t.namespace, selector)
	if err != nil {
		return nil, t.fail("list gameservers", "", err)
	}
	servers := make([]fleet.RunningServer, 0, len(list.Items))
	for _, gs := range list.Items {
		label := gs.Labels[fleet.ResolutionLabel]
		if t.conn != nil && (!validServerName(gs.Name) || len(validation.IsValidLabelValue(label)) > 0) {
			return nil, badAnswer("list gameservers")
		}
		servers = append(servers, fleet.RunningServer{
			BackendRef: t.namespace + "/" + gs.Name,
			Label:      label,
			Status:     translateState(gs.Status.State),
		})
	}
	return servers, nil
}

func (a clientsetAdapter) ListGameServers(ctx context.Context, namespace, selector string) (*agonesv1.GameServerList, error) {
	return a.cs.AgonesV1().GameServers(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
}
