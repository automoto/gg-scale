package agones

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	agonesclientset "agones.dev/agones/pkg/client/clientset/versioned"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/netguard"
)

// A project connection names the tenant's own Kubernetes cluster with
// Agones. The host sends its values in each call. The tenant chose the
// address and the credentials, so both are hostile input:
//
//   - The client of a connection is built from the values of the call only:
//     no kubeconfig, no exec or auth provider plugin, no file, no value of
//     the environment, no in-cluster config.
//   - Each dial checks the resolved address against the address policy with
//     the allow-list that the host sent (Connection.AllowedCIDRs), never a
//     value of the settings. There is no proxy, and no redirect is followed.
//   - TLS is checked with the CA certificate of the connection only.
//   - An error holds no text of the cluster and no credential.

// The keys of the connection fields.
const (
	fieldAPIURL    = "api_url"
	fieldNamespace = "namespace"
	fieldToken     = "service_account_token"
	fieldCA        = "ca_certificate"
)

// ConnectionLabel is the label that ties a server that the plugin started
// on a project connection to that connection. The plugin sets it, and
// ProjectLabel, on each server that it starts on a connection.
const ConnectionLabel = "ggscale.dev/connection"

// The fixed limits of a connection client.
const (
	maxCABytes          = 65536
	dialTimeout         = 10 * time.Second
	tlsHandshakeTimeout = 10 * time.Second
	responseHeaderTime  = 30 * time.Second
	idleConnTimeout     = 90 * time.Second
	maxIdleConnsPerHost = 4
	maxHeaderBytes      = 65536
	// maxObjectBytes caps the body of an answer with one object: allocate,
	// status, delete, the version of a health check and the access reviews.
	// The plugin process is shared, so a cluster cannot make it hold a
	// large answer.
	maxObjectBytes = 1048576
	// maxListBytes caps the body of a list of game servers and of a whole
	// watch stream.
	maxListBytes = 33554432
)

// Fields are the values of a connection: the address of the API server,
// the namespace of the game servers, a service account token and the CA
// certificate of the API server. No kubeconfig, so no exec entry.
func (b *Backend) Fields() []fleet.ConnectionField {
	return []fleet.ConnectionField{
		{Key: fieldAPIURL, Label: "API server URL", Help: "The https address of the Kubernetes API server, for example https://k8s.example.com:6443.", Type: fleet.FieldURL, Required: true, LockedWhileActive: true},
		// The namespace is only a part of the request paths and of the access
		// review: the client takes its address from api_url and its TLS trust
		// from ca_certificate (buildConnClient), so a new namespace keeps the
		// token.
		{Key: fieldNamespace, Label: "Namespace", Help: "The namespace of the Agones fleets: lowercase letters, digits and -, at most 63 characters.", Type: fleet.FieldText, Required: true, LockedWhileActive: true, NotAddress: true, MaxLength: validation.DNS1123LabelMaxLength},
		{Key: fieldToken, Label: "Service account token", Help: "A token of a service account that can allocate and delete game servers in the namespace.", Type: fleet.FieldSecret, Required: true},
		{Key: fieldCA, Label: "CA certificate", Help: "The PEM CA certificate of the API server.", Type: fleet.FieldCertificate, Required: true, MaxLength: maxCABytes},
	}
}

// permission is one permission that a game server start needs in the
// namespace of the connection.
type permission struct {
	verb, group, resource string
}

// name is the form that a connection test shows, for example
// "create gameserverallocations.allocation.agones.dev".
func (p permission) name() string { return p.verb + " " + p.resource + "." + p.group }

var permissions = []permission{
	{"create", "allocation.agones.dev", "gameserverallocations"},
	{"get", "agones.dev", "gameservers"},
	{"list", "agones.dev", "gameservers"},
	{"watch", "agones.dev", "gameservers"},
	{"delete", "agones.dev", "gameservers"},
}

// PermissionNames are the names of the permissions that a connection test
// checks, in order. A missing permission is reported with one of them only.
func PermissionNames() []string {
	out := make([]string, 0, len(permissions))
	for _, p := range permissions {
		out = append(out, p.name())
	}
	return out
}

// The errors of a connection that did not build. Each is one of the fixed
// connection errors.
var (
	errBadURL       = fmt.Errorf("agones: the api_url of the connection is not an https URL with a host: %w", fleet.ErrConnectionAddressRefused)
	errBadNamespace = fmt.Errorf("agones: the namespace of the connection is not a DNS-1123 label: %w", fleet.ErrConnectionPlugin)
	errNoToken      = fmt.Errorf("agones: the connection has no service account token: %w", fleet.ErrConnectionSecretMissing)
	errBadToken     = fmt.Errorf("agones: the service account token of the connection has a character that a header cannot hold: %w", fleet.ErrConnectionCredentials)
	errBadCA        = fmt.Errorf("agones: the CA certificate of the connection does not parse: %w", fleet.ErrConnectionTLS)
	errBadAllowList = fmt.Errorf("agones: the address allow-list of the host does not parse: %w", fleet.ErrConnectionPlugin)
	errRedirect     = errors.New("agones: the API server answered with a redirect, which is not followed")
	errOtherHost    = errors.New("agones: a request to another host than the API server of the connection")
	errTooLong      = errors.New("agones: the answer of the API server is too long")
)

// errNoConnection is a connection test without a connection.
var errNoConnection = fmt.Errorf("agones: a connection test needs a connection: %w", fleet.ErrConnectionPlugin)

// TestConnection checks a connection with a client that is not cached (a
// forget or a newer version closes it too), within the total time limit
// of a call: the
// address (the address policy), TLS with the CA of the connection, the
// credentials, and each permission that a game server start needs in the
// namespace. A missing permission is in the result; each other failure is
// one fixed connection error.
func (b *Backend) TestConnection(ctx context.Context, conn *fleet.Connection) (fleet.TestResult, error) {
	if conn == nil {
		return fleet.TestResult{}, errNoConnection
	}
	c, release, err := b.conns.acquireTest(conn)
	if err != nil {
		return fleet.TestResult{}, err
	}
	defer release()
	ctx, end := b.callContext(ctx, c.ctx)
	defer end()
	if err := c.api.Ping(ctx); err != nil {
		return fleet.TestResult{}, connError("test", err)
	}
	var missing []string
	for _, p := range permissions {
		allowed, err := c.allowed(ctx, p)
		if err != nil {
			return fleet.TestResult{}, connError("access review", err)
		}
		if !allowed {
			missing = append(missing, p.name())
		}
	}
	return fleet.TestResult{Reachable: true, CredentialsOK: true, MissingPermissions: missing}, nil
}

// allowed asks the cluster whether the credentials of the connection have p
// in the namespace of the connection.
func (c *connClient) allowed(ctx context.Context, p permission) (bool, error) {
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: c.namespace, Verb: p.verb, Group: p.group, Resource: p.resource,
		},
	}}
	got, err := c.authz.SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return got.Status.Allowed, nil
}

// ForgetConnection drops the cached client of a connection and ends its
// watch streams. The host calls it after a credential replace and a delete.
func (b *Backend) ForgetConnection(_ context.Context, id int64) error {
	b.conns.forget(id)
	return nil
}

// SweepIdleClients drops each connection client that no call used for the
// idle time of the cache. The plugin binary calls it on a timer.
func (b *Backend) SweepIdleClients() {
	b.conns.sweep()
}

// connSettings are the checked values of a connection.
type connSettings struct {
	apiURL    *url.URL
	namespace string
	token     string
	roots     *x509.CertPool
	policy    netguard.Policy
}

// parseConnection checks the values of conn. It never reads a value of the
// settings for the address policy: the allow-list comes from the host.
func parseConnection(conn *fleet.Connection) (connSettings, error) {
	u, err := parseAPIURL(conn.Settings[fieldAPIURL])
	if err != nil {
		return connSettings{}, err
	}
	namespace := conn.Settings[fieldNamespace]
	if len(validation.IsDNS1123Label(namespace)) > 0 {
		return connSettings{}, errBadNamespace
	}
	token := conn.Secrets[fieldToken]
	if token == "" {
		return connSettings{}, errNoToken
	}
	if strings.ContainsFunc(token, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return connSettings{}, errBadToken
	}
	ca := conn.Settings[fieldCA]
	roots := x509.NewCertPool()
	if len(ca) > maxCABytes || !roots.AppendCertsFromPEM([]byte(ca)) {
		return connSettings{}, errBadCA
	}
	allowed := make([]netip.Prefix, 0, len(conn.AllowedCIDRs))
	for _, raw := range conn.AllowedCIDRs {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return connSettings{}, errBadAllowList
		}
		allowed = append(allowed, p.Masked())
	}
	// The ports come from the host too (FLEET_CONNECTION_ALLOWED_PORTS); with
	// none the policy allows only its default ports.
	policy := netguard.Policy{Allowed: allowed, Ports: slices.Clone(conn.AllowedPorts)}
	return connSettings{apiURL: u, namespace: namespace, token: token, roots: roots, policy: policy}, nil
}

// parseAPIURL accepts an https URL with a host, an optional port and path,
// and no user, query or fragment.
func parseAPIURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Hostname() == "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errBadURL
	}
	return u, nil
}

// connClient is the client of one connection. Its transport, and so its
// pool of open connections, is its own.
type connClient struct {
	version     int64
	fingerprint [32]byte
	namespace   string
	api         clientsetAdapter
	authz       authorizationv1client.AuthorizationV1Interface
	http        *http.Client
	transport   *http.Transport
	// ctx ends when the client is closed; each watch stream of the client
	// ends with it.
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

// newClientShell is a client of conn with the transport tr and no API
// clients yet.
func newClientShell(conn *fleet.Connection, tr *http.Transport) *connClient {
	ctx, cancel := context.WithCancel(context.Background())
	return &connClient{
		version:     conn.Version,
		fingerprint: fingerprintOf(conn),
		namespace:   conn.Settings[fieldNamespace],
		transport:   tr,
		ctx:         ctx,
		cancel:      cancel,
	}
}

// dialFunc opens a network connection.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// newConnClient builds the client of conn from its values only.
func newConnClient(conn *fleet.Connection) (*connClient, error) {
	return buildConnClient(conn, nil)
}

// buildConnClient builds the client of conn. wrap, when not nil, gets the
// dialer with the address check and returns the dial function of the
// transport: tests use it to connect only to a loopback listener.
func buildConnClient(conn *fleet.Connection, wrap func(*net.Dialer) dialFunc) (*connClient, error) {
	s, err := parseConnection(conn)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second, Control: s.policy.Control}
	dial := dialer.DialContext
	if wrap != nil {
		dial = wrap(dialer)
	}
	tr := &http.Transport{
		// Never a proxy: the dialer check would see only the proxy address.
		Proxy:                  nil,
		DialContext:            dial,
		TLSClientConfig:        &tls.Config{RootCAs: s.roots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    tlsHandshakeTimeout,
		ResponseHeaderTimeout:  responseHeaderTime,
		IdleConnTimeout:        idleConnTimeout,
		MaxIdleConnsPerHost:    maxIdleConnsPerHost,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}
	c := newClientShell(conn, tr)
	c.http = &http.Client{
		Transport:     &guardedTransport{next: tr, host: s.apiURL.Host, token: s.token},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
	}
	// The config holds no credential and no TLS value: the http client
	// carries both, so client-go builds no transport of its own.
	cfg := &rest.Config{
		Host:           s.apiURL.String(),
		UserAgent:      "ggscale-fleet-agones",
		WarningHandler: rest.NoWarnings{},
		ContentConfig:  rest.ContentConfig{ContentType: "application/json", AcceptContentTypes: "application/json"},
	}
	cs, err := agonesclientset.NewForConfigAndClient(cfg, c.http)
	if err != nil {
		c.close()
		return nil, fmt.Errorf("agones: the client of the connection: %w", fleet.ErrConnectionPlugin)
	}
	authz, err := authorizationv1client.NewForConfigAndClient(cfg, c.http)
	if err != nil {
		c.close()
		return nil, fmt.Errorf("agones: the access review client of the connection: %w", fleet.ErrConnectionPlugin)
	}
	c.api, c.authz = clientsetAdapter{cs}, authz
	return c, nil
}

// close ends the watch streams of the client and closes its idle
// connections.
func (c *connClient) close() {
	c.closeOnce.Do(func() {
		c.cancel()
		c.transport.CloseIdleConnections()
	})
}

// isClosed reports whether close ran.
func (c *connClient) isClosed() bool { return c.ctx.Err() != nil }

// Format prints no value of the client: it holds the token.
func (c *connClient) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "agones connection client")
}

// guardedTransport sends each request of a connection: only to the API
// server of the connection, with the token of the connection. It refuses a
// redirect and caps the length of each answer.
type guardedTransport struct {
	next  http.RoundTripper
	host  string
	token string
}

func (t *guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Host, t.host) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errOtherHost
	}
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+t.token)
	resp, err := t.next.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, errRedirect
	}
	limit := int64(maxObjectBytes)
	if isListOrWatch(req) {
		limit = maxListBytes
	}
	resp.Body = &cappedBody{rc: resp.Body, left: limit}
	return resp, nil
}

// isListOrWatch reports whether req lists or watches game servers: the only
// requests whose answer can be long.
func isListOrWatch(req *http.Request) bool {
	return req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/gameservers")
}

// Format prints no value of the transport: it holds the token.
func (t *guardedTransport) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "agones connection transport")
}

// cappedBody fails a read past its limit.
type cappedBody struct {
	rc   io.ReadCloser
	left int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errTooLong
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	return n, err
}

func (b *cappedBody) Close() error { return b.rc.Close() }
