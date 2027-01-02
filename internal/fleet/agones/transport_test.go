package agones

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/automoto/gg-scale/internal/fleet"
)

const transportToken = "tok-TRANSPORTMARKER-9c"

// testCA is a PEM CA certificate that parses.
func testCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func transportConn(t *testing.T, id int64, allowed ...string) *fleet.Connection {
	t.Helper()
	return &fleet.Connection{
		ID: id, Version: 1, TenantID: 1, ProjectID: 2,
		Settings: map[string]string{
			"api_url":        "https://203.0.113.7:6443",
			"namespace":      "tenant-ns",
			"ca_certificate": testCA(t),
		},
		Secrets:      fleet.Secrets{"service_account_token": transportToken},
		AllowedCIDRs: allowed,
	}
}

func buildClient(t *testing.T, conn *fleet.Connection) *connClient {
	t.Helper()
	c, err := newConnClient(conn)
	require.NoError(t, err)
	t.Cleanup(c.close)
	return c
}

// A proxy sees only the proxy address in the dialer check, so it could reach
// any host: the transport of a connection never has one.
func TestConnClient_should_have_no_proxy(t *testing.T) {
	c := buildClient(t, transportConn(t, 1))

	assert.Nil(t, c.transport.Proxy)
}

func TestConnClient_should_check_tls_with_the_ca_of_the_connection(t *testing.T) {
	c := buildClient(t, transportConn(t, 1))

	tlsCfg := c.transport.TLSClientConfig
	assert.Equal(t, []any{false, true}, []any{tlsCfg.InsecureSkipVerify, tlsCfg.RootCAs != nil})
}

func TestConnClient_should_refuse_tls_below_version_1_2(t *testing.T) {
	c := buildClient(t, transportConn(t, 1))

	assert.Equal(t, uint16(tls.VersionTLS12), c.transport.TLSClientConfig.MinVersion)
}

func TestConnClient_should_check_each_dialed_address(t *testing.T) {
	c := buildClient(t, transportConn(t, 1))

	_, err := c.transport.DialContext(t.Context(), "tcp", "127.0.0.1:1")

	assert.ErrorContains(t, err, "address not allowed")
}

func TestConnClients_of_two_connections_should_not_share_a_transport(t *testing.T) {
	a := buildClient(t, transportConn(t, 1, "127.0.0.0/8"))
	b := buildClient(t, transportConn(t, 2))

	assert.NotSame(t, a.transport, b.transport)
}

// The clients use the http client of the connection, never one from the
// client-go transport cache.
func TestConnClient_should_send_each_request_through_its_own_http_client(t *testing.T) {
	c := buildClient(t, transportConn(t, 1))

	agones := c.api.cs.AgonesV1().RESTClient().(*rest.RESTClient).Client
	allocation := c.api.cs.AllocationV1().RESTClient().(*rest.RESTClient).Client
	discovery := c.api.cs.Discovery().RESTClient().(*rest.RESTClient).Client
	authz := c.authz.RESTClient().(*rest.RESTClient).Client
	assert.Equal(t, []bool{true, true, true, true}, []bool{agones == c.http, allocation == c.http, discovery == c.http, authz == c.http})
}

func TestConnClient_http_client_should_not_follow_a_redirect(t *testing.T) {
	c := buildClient(t, transportConn(t, 1))

	err := c.http.CheckRedirect(&http.Request{}, nil)

	assert.ErrorIs(t, err, errRedirect)
}

func TestConnClient_should_not_print_the_token(t *testing.T) {
	c := buildClient(t, transportConn(t, 1))

	text := fmt.Sprintf("%v %+v %#v %s %v %+v %#v", c, c, c, c, c.http.Transport, c.http.Transport, c.http.Transport)

	assert.NotContains(t, text, transportToken)
}

func TestGuardedTransport_should_refuse_a_request_to_another_host(t *testing.T) {
	c := buildClient(t, transportConn(t, 1))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://203.0.113.8:6443/version", nil)
	require.NoError(t, err)

	_, err = c.http.Transport.RoundTrip(req)

	assert.ErrorIs(t, err, errOtherHost)
}

// sizedAnswer answers each request with a body of size bytes, with a
// Content-Length or chunked.
type sizedAnswer struct {
	size    int
	chunked bool
}

func (a sizedAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(make([]byte, a.size))), Request: req, ContentLength: int64(a.size)}
	if a.chunked {
		resp.ContentLength = -1
		resp.TransferEncoding = []string{"chunked"}
	}
	return resp, nil
}

// One byte over the limit of its kind of answer is too long, also with no
// Content-Length.
func TestGuardedTransport_should_refuse_an_answer_one_byte_over_its_limit(t *testing.T) {
	object := "https://api.example/apis/agones.dev/v1/namespaces/n/gameservers/gs-1"
	list := "https://api.example/apis/agones.dev/v1/namespaces/n/gameservers"
	cases := map[string]struct {
		url     string
		size    int
		chunked bool
	}{
		"object":         {object, maxObjectBytes + 1, false},
		"object chunked": {object, maxObjectBytes + 1, true},
		"list chunked":   {list, maxListBytes + 1, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tr := &guardedTransport{next: sizedAnswer{size: tc.size, chunked: tc.chunked}, host: "api.example", token: "t"}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, nil)
			require.NoError(t, err)
			resp, err := tr.RoundTrip(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()

			_, err = io.ReadAll(resp.Body)

			reason, class := classify(fmt.Errorf("read: %w", err))
			assert.Equal(t, []any{"the answer of the API server is too long", fleet.ErrConnectionPlugin}, []any{reason, class})
		})
	}
}
