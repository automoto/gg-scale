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
	"net/url"
	"strconv"
	"strings"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	agonesclientset "agones.dev/agones/pkg/client/clientset/versioned"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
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
}

// ProjectLabel is the GameServer label that ties a server to a Game
// Project when ProjectIsolation is on. Only the server sets it.
const ProjectLabel = "ggscale.dev/project"

// Backend allocates Agones GameServers.
type Backend struct {
	cfg Config
}

// New builds a Backend, validating that the operator supplied enough
// host-level config (API client + default namespace).
func New(cfg Config) (*Backend, error) {
	if cfg.API == nil {
		return nil, errors.New("agones: API is required")
	}
	if cfg.Namespace == "" {
		return nil, errors.New("agones: Namespace is required")
	}
	return &Backend{cfg: cfg}, nil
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

// ErrNoProjectConnection is the answer to a call with a project connection.
// The backend serves only its platform cluster, and a call for a project
// connection must never reach that cluster. It does not wrap
// fleet.ErrUnsupported: callers read that as "no such call" and go on.
var ErrNoProjectConnection = errors.New("agones: this plugin does not serve a project connection yet")

// platformOnly refuses a call with a project connection.
func platformOnly(conn *fleet.Connection) error {
	if conn != nil {
		return ErrNoProjectConnection
	}
	return nil
}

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
	if err := platformOnly(conn); err != nil {
		return nil, err
	}
	tmpl := TemplateFromConfig(req.Config)
	namespace := b.resolveNamespace(tmpl.Namespace)
	selector := selectorWithRegion(tmpl.SelectorLabels, req.Region)
	if b.cfg.ProjectIsolation {
		if req.ProjectID <= 0 {
			return nil, errors.New("agones: project isolation needs the project id of the allocation")
		}
		// Set last, so a stored selector of an old row cannot change it.
		selector[ProjectLabel] = strconv.FormatInt(req.ProjectID, 10)
	}
	gsa := &allocationv1.GameServerAllocation{
		Spec: allocationv1.GameServerAllocationSpec{
			MetaPatch: allocationv1.MetaPatch{Labels: req.Labels},
			Selectors: []allocationv1.GameServerSelector{
				{
					LabelSelector: metav1.LabelSelector{MatchLabels: selector},
				},
			},
		},
	}
	result, err := b.cfg.API.CreateGameServerAllocation(ctx, namespace, gsa)
	if err != nil {
		return nil, fmt.Errorf("agones: allocate: %w", err)
	}
	if result.Status.State == allocationv1.GameServerAllocationUnAllocated {
		return nil, fmt.Errorf("agones: allocate state=%s: %w", result.Status.State, fleet.ErrCapacity)
	}
	if result.Status.State != allocationv1.GameServerAllocationAllocated {
		return nil, fmt.Errorf("agones: allocate state=%s gs=%q", result.Status.State, result.Status.GameServerName)
	}
	port := int32(0)
	if len(result.Status.Ports) > 0 {
		port = result.Status.Ports[0].Port
	}
	if result.Status.Address == "" || port == 0 {
		return nil, fmt.Errorf("agones: allocated gs %q has no address/port", result.Status.GameServerName)
	}
	// The allocation Status doesn't carry the port protocol. Read it
	// off the GameServer Spec so the matchmaker response can include a
	// protocol_hint. A GetGameServer call hits the informer cache in-
	// cluster and adds a few milliseconds; on failure we log via the
	// returned error and leave Protocol empty rather than fail the
	// allocation — protocol_hint is observability, not a hard contract.
	protocol := ""
	if gs, getErr := b.cfg.API.GetGameServer(ctx, namespace, result.Status.GameServerName); getErr == nil && gs != nil && gs.Spec.Ports != nil && len(gs.Spec.Ports) > 0 {
		protocol = strings.ToLower(string(gs.Spec.Ports[0].Protocol))
	}
	return &fleet.Allocation{
		BackendRef: namespace + "/" + result.Status.GameServerName,
		Address:    fmt.Sprintf("%s:%d", result.Status.Address, port),
		Protocol:   protocol,
		Status:     fleet.StatusReady,
	}, nil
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
	if err := platformOnly(conn); err != nil {
		return err
	}
	namespace, name := b.splitBackendRef(backendRef)
	if name == "" {
		return nil
	}
	if err := b.cfg.API.DeleteGameServer(ctx, namespace, name, metav1.DeleteOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("agones: delete gs %q: %w", name, err)
	}
	return nil
}

// Status maps the current GameServer CR state into the fleet lifecycle.
func (b *Backend) Status(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, backendRef string) (fleet.Status, error) {
	if err := platformOnly(conn); err != nil {
		return fleet.StatusFailed, err
	}
	namespace, name := b.splitBackendRef(backendRef)
	gs, err := b.cfg.API.GetGameServer(ctx, namespace, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fleet.StatusShutdown, nil
		}
		return fleet.StatusFailed, fmt.Errorf("agones: get gs %q: %w", name, err)
	}
	return translateState(gs.Status.State), nil
}

// Watch consumes the API-supplied event stream and surfaces fleet
// StatusUpdates. The channel closes when the source closes or ctx is
// cancelled.
func (b *Backend) Watch(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, backendRef string) (<-chan fleet.StatusUpdate, error) {
	if err := platformOnly(conn); err != nil {
		return nil, err
	}
	namespace, name := b.splitBackendRef(backendRef)
	src, err := b.cfg.API.WatchGameServer(ctx, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("agones: watch gs %q: %w", name, err)
	}
	out := make(chan fleet.StatusUpdate, 4)
	go func() {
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
					select {
					case out <- fleet.StatusUpdate{Status: fleet.StatusFailed, Err: ev.Err}:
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
	if err := platformOnly(conn); err != nil {
		return err
	}
	return b.cfg.API.Ping(ctx)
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

func (a clientsetAdapter) Ping(ctx context.Context) error {
	_, err := a.cs.Discovery().ServerVersion()
	if err != nil {
		return err
	}
	_ = ctx
	return nil
}

// CleanupResolution removes all servers tagged by an interrupted allocation.
// With ProjectIsolation on, it also selects by the ProjectLabel of projectID.
func (b *Backend) CleanupResolution(ctx context.Context, conn *fleet.Connection, projectID int64, id string, config map[string]string) error {
	if err := platformOnly(conn); err != nil {
		return err
	}
	api, ok := b.cfg.API.(interface {
		ListGameServers(context.Context, string, string) (*agonesv1.GameServerList, error)
	})
	if !ok {
		return fleet.ErrUnsupported
	}
	selector := fleet.ResolutionLabel + "=" + id
	if b.cfg.ProjectIsolation {
		if projectID <= 0 {
			return errors.New("agones: project isolation needs the project id of the allocation")
		}
		selector += "," + ProjectLabel + "=" + strconv.FormatInt(projectID, 10)
	}
	namespace := b.resolveNamespace(TemplateFromConfig(config).Namespace)
	servers, err := api.ListGameServers(ctx, namespace, selector)
	if err != nil {
		return err
	}
	for _, server := range servers.Items {
		if err := b.cfg.API.DeleteGameServer(ctx, namespace, server.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// ListServers lists the labelled GameServers of the namespace. Without
// ProjectIsolation a fleet can name any namespace, so there is no such list.
func (b *Backend) ListServers(ctx context.Context, conn *fleet.Connection) ([]fleet.RunningServer, error) {
	if err := platformOnly(conn); err != nil {
		return nil, err
	}
	api, ok := b.cfg.API.(interface {
		ListGameServers(context.Context, string, string) (*agonesv1.GameServerList, error)
	})
	if !ok || !b.cfg.ProjectIsolation {
		return nil, fleet.ErrUnsupported
	}
	list, err := api.ListGameServers(ctx, b.cfg.Namespace, fleet.ResolutionLabel)
	if err != nil {
		return nil, fmt.Errorf("agones: list gameservers: %w", err)
	}
	servers := make([]fleet.RunningServer, 0, len(list.Items))
	for _, gs := range list.Items {
		servers = append(servers, fleet.RunningServer{
			BackendRef: b.cfg.Namespace + "/" + gs.Name,
			Label:      gs.Labels[fleet.ResolutionLabel],
			Status:     translateState(gs.Status.State),
		})
	}
	return servers, nil
}

func (a clientsetAdapter) ListGameServers(ctx context.Context, namespace, selector string) (*agonesv1.GameServerList, error) {
	return a.cs.AgonesV1().GameServers(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
}
