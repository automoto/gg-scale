package agones_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/automoto/gg-scale/internal/fleet"
)

// testMarker is a text that a hostile cluster puts in its answers. It must
// never reach an error or a log line of the plugin.
const testMarker = "BODYMARKER-7f3a"

// cluster is a fake Kubernetes API with Agones. It records each request.
type cluster struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []recorded
	conns    int
	// fail, when set, answers each request with this status code, the
	// marker in the body and in a header.
	fail int
	// redirect, when set, answers each request with a 302 to this URL.
	redirect string
	// denied are the "verb resource" pairs that an access review refuses.
	denied map[string]bool
	// hang blocks each request until the request context ends.
	hang bool
	// hangAuth, when set, blocks each request with this Authorization
	// header until the request context ends.
	hangAuth string
	// answer, when set, changes the status of each allocation answer.
	answer func(s *allocationv1.GameServerAllocationStatus)
	// protocol, when set, is the port protocol of each game server.
	protocol corev1.Protocol
	// items, when set, are the game servers of each list answer.
	items []agonesv1.GameServer
	// pad, when more than 0, adds this many bytes to each answer whose
	// path holds padPath (each answer when padPath is empty).
	pad     int
	padPath string
}

// padding is the annotations that make an answer to r longer, or nil.
func (c *cluster) padding(r *http.Request) map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pad == 0 || !strings.Contains(r.URL.Path, c.padPath) {
		return nil
	}
	return map[string]string{"pad": strings.Repeat("a", c.pad)}
}

type recorded struct {
	method    string
	path      string
	auth      string
	namespace string
	labels    map[string]string // the meta patch labels of an allocation
	selector  map[string]string // the selector of an allocation
	query     string            // the label selector of a list
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{denied: map[string]bool{}}
	c.srv = httptest.NewUnstartedServer(c.handler())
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

// caPEM is the PEM certificate of the fake cluster.
func (c *cluster) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.srv.Certificate().Raw}))
}

func (c *cluster) snapshot() []recorded {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recorded(nil), c.requests...)
}

func (c *cluster) connCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conns
}

func (c *cluster) set(f func(c *cluster)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

func (c *cluster) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"major": "1", "minor": "30", "gitVersion": "v1.30.0", "pad": c.padding(r)["pad"]})
	})
	mux.HandleFunc("POST /apis/allocation.agones.dev/v1/namespaces/{ns}/gameserverallocations", c.allocate)
	mux.HandleFunc("GET /apis/agones.dev/v1/namespaces/{ns}/gameservers/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("name") == "gone" {
			writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound)
			return
		}
		gs := gameServer(r.PathValue("name"), r.PathValue("ns"), agonesv1.GameServerStateAllocated, nil)
		gs.Annotations = c.padding(r)
		c.mu.Lock()
		if c.protocol != "" {
			gs.Spec.Ports[0].Protocol = c.protocol
		}
		c.mu.Unlock()
		writeJSON(w, gs)
	})
	mux.HandleFunc("DELETE /apis/agones.dev/v1/namespaces/{ns}/gameservers/{name}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess, Message: c.padding(r)["pad"]})
	})
	mux.HandleFunc("GET /apis/agones.dev/v1/namespaces/{ns}/gameservers", c.listOrWatch)
	mux.HandleFunc("POST /apis/authorization.k8s.io/v1/selfsubjectaccessreviews", c.review)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.requests = append(c.requests, recorded{
			method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"),
			namespace: namespaceOf(r.URL.Path), query: r.URL.Query().Get("labelSelector"),
		})
		fail, redirect := c.fail, c.redirect
		hang := c.hang || (c.hangAuth != "" && c.hangAuth == r.Header.Get("Authorization"))
		c.mu.Unlock()
		switch {
		case hang:
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		case redirect != "":
			http.Redirect(w, r, redirect+r.URL.Path, http.StatusFound)
		case fail != 0:
			w.Header().Set("X-Echo", testMarker+" "+r.Header.Get("Authorization"))
			w.Header().Set("Warning", `299 - "`+testMarker+" "+r.Header.Get("Authorization")+`"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fail)
			_ = json.NewEncoder(w).Encode(metav1.Status{
				TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
				Status:   metav1.StatusFailure, Code: int32(fail), //nolint:gosec // a test status code
				Reason:  metav1.StatusReason(testMarker),
				Message: testMarker + " " + r.Header.Get("Authorization"),
			})
		default:
			mux.ServeHTTP(w, r)
		}
	})
}

// record adds the allocation details to the last request.
func (c *cluster) record(f func(r *recorded)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.requests[len(c.requests)-1])
}

func (c *cluster) allocate(w http.ResponseWriter, r *http.Request) {
	var gsa allocationv1.GameServerAllocation
	if err := json.NewDecoder(r.Body).Decode(&gsa); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	c.record(func(rec *recorded) {
		rec.labels = gsa.Spec.MetaPatch.Labels
		rec.selector = gsa.Spec.Selectors[0].MatchLabels
	})
	gsa.TypeMeta = metav1.TypeMeta{Kind: "GameServerAllocation", APIVersion: "allocation.agones.dev/v1"}
	gsa.Annotations = c.padding(r)
	gsa.Status = allocationv1.GameServerAllocationStatus{
		State:          allocationv1.GameServerAllocationAllocated,
		GameServerName: "gs-1",
		Address:        "203.0.113.5",
		Ports:          []agonesv1.GameServerStatusPort{{Name: "default", Port: 7777}},
	}
	c.mu.Lock()
	answer := c.answer
	c.mu.Unlock()
	if answer != nil {
		answer(&gsa.Status)
	}
	writeJSON(w, gsa)
}

func (c *cluster) listOrWatch(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("watch") == "true" {
		gs := gameServer("gs-1", r.PathValue("ns"), agonesv1.GameServerStateReady, nil)
		gs.Annotations = c.padding(r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "MODIFIED", "object": gs})
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
		return
	}
	gs := gameServer("gs-2", r.PathValue("ns"), agonesv1.GameServerStateReady, map[string]string{fleet.ResolutionLabel: "mm_1"})
	gs.Annotations = c.padding(r)
	items := []agonesv1.GameServer{gs}
	c.mu.Lock()
	if c.items != nil {
		items = c.items
	}
	c.mu.Unlock()
	writeJSON(w, agonesv1.GameServerList{
		TypeMeta: metav1.TypeMeta{Kind: "GameServerList", APIVersion: "agones.dev/v1"},
		Items:    items,
	})
}

func (c *cluster) review(w http.ResponseWriter, r *http.Request) {
	var review authorizationv1.SelfSubjectAccessReview
	if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	attrs := review.Spec.ResourceAttributes
	c.mu.Lock()
	denied := c.denied[attrs.Verb+" "+attrs.Resource+"."+attrs.Group]
	c.requests[len(c.requests)-1].namespace = attrs.Namespace
	c.mu.Unlock()
	review.TypeMeta = metav1.TypeMeta{Kind: "SelfSubjectAccessReview", APIVersion: "authorization.k8s.io/v1"}
	review.Annotations = c.padding(r)
	review.Status = authorizationv1.SubjectAccessReviewStatus{Allowed: !denied}
	writeJSON(w, review)
}

func gameServer(name, namespace string, state agonesv1.GameServerState, labels map[string]string) agonesv1.GameServer {
	return agonesv1.GameServer{
		TypeMeta:   metav1.TypeMeta{Kind: "GameServer", APIVersion: "agones.dev/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Spec:       agonesv1.GameServerSpec{Ports: []agonesv1.GameServerPort{{Name: "default", Protocol: corev1.ProtocolUDP}}},
		Status:     agonesv1.GameServerStatus{State: state},
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Code: int32(code), Reason: reason, //nolint:gosec // a test status code
	})
}

// connTo is a connection to the fake cluster c with the token and the
// namespace given, the loopback network on the host allow-list, and the
// port of c on the host port list.
func connTo(c *cluster, id, version int64, token, namespace string) *fleet.Connection {
	return &fleet.Connection{
		ID: id, Version: version, TenantID: 1, ProjectID: 2,
		Settings: map[string]string{
			"api_url":        c.srv.URL,
			"namespace":      namespace,
			"ca_certificate": c.caPEM(),
		},
		Secrets:      fleet.Secrets{"service_account_token": token},
		AllowedCIDRs: []string{"127.0.0.0/8"},
		AllowedPorts: []uint16{portNumberOf(c)},
	}
}

// portNumberOf is the port of the fake cluster c.
func portNumberOf(c *cluster) uint16 {
	return uint16(c.srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a TCP port fits
}

// otherCA is a PEM CA certificate that did not sign the certificate of the
// fake cluster. Each httptest server has the same certificate.
func otherCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "other ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// namespaceOf returns the namespace part of a Kubernetes API path, or "".
func namespaceOf(path string) string {
	_, rest, ok := strings.Cut(path, "/namespaces/")
	if !ok {
		return ""
	}
	ns, _, _ := strings.Cut(rest, "/")
	return ns
}
