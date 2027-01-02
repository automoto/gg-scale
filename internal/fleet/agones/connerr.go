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
	"syscall"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/netguard"
)

// connError is the error of a failed Kubernetes call on a project
// connection. It never wraps the error of the call: that text can hold what
// the cluster answered, and a cluster can echo a request header. It names
// the call, a fixed reason, and one fixed connection error.
func connError(op string, err error) error {
	reason, class := classify(err)
	return fmt.Errorf("agones: %s: %s: %w", op, reason, class)
}

// classify returns a fixed reason and the connection error of err.
func classify(err error) (string, *fleet.ConnectionError) {
	var (
		ce      *fleet.ConnectionError
		tooLong *http.MaxBytesError
	)
	switch {
	case errors.As(err, &ce):
		return "the connection is not usable", ce
	case errors.Is(err, netguard.ErrRefused), isDNSError(err):
		// A name that does not resolve reads as a refused address: outside
		// the allow-list a tenant must not learn whether an internal name
		// exists. This case comes before the timeout case, as a DNS
		// timeout is a net.Error with Timeout true.
		return "the address policy refused the address of the API server", fleet.ErrConnectionAddressRefused
	case errors.Is(err, errRedirect):
		return "the API server answered with a redirect, which is not followed", fleet.ErrConnectionAddressRefused
	case errors.Is(err, errOtherHost):
		return "a request to another host was refused", fleet.ErrConnectionAddressRefused
	case errors.As(err, &tooLong):
		return "the answer of the API server is too long", fleet.ErrConnectionPlugin
	case isTLSError(err):
		return "the TLS check of the API server failed", fleet.ErrConnectionTLS
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), isTimeout(err):
		return "the API server did not answer in time", fleet.ErrConnectionTimeout
	}
	if code, ok := statusCode(err); ok {
		return fmt.Sprintf("the API server answered status %d", code), classOfStatus(code)
	}
	if isNetworkError(err) {
		return "the API server does not answer", fleet.ErrConnectionUnreachable
	}
	return "the call failed", fleet.ErrConnectionPlugin
}

// statusCode returns the HTTP status of an answer of the API server.
func statusCode(err error) (int32, bool) {
	var s apierrors.APIStatus
	if !errors.As(err, &s) {
		return 0, false
	}
	return s.Status().Code, true
}

// classOfStatus maps an HTTP status to a connection error. The status comes
// from the Kubernetes status in the answer body, which a tenant's cluster
// writes, so that cluster chooses the class of its own calls. For a stop, a
// 404 reads as "already gone" (see Deallocate); a cluster can do that for
// its own servers only, as a real 404 does.
func classOfStatus(code int32) *fleet.ConnectionError {
	switch code {
	case http.StatusUnauthorized:
		return fleet.ErrConnectionCredentials
	case http.StatusForbidden:
		return fleet.ErrConnectionPermissions
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusTooManyRequests:
		return fleet.ErrConnectionUnreachable
	default:
		return fleet.ErrConnectionPlugin
	}
}

func isTLSError(err error) bool {
	var (
		verify    *tls.CertificateVerificationError
		record    tls.RecordHeaderError
		alert     tls.AlertError
		authority x509.UnknownAuthorityError
		hostname  x509.HostnameError
		invalid   x509.CertificateInvalidError
	)
	return errors.As(err, &verify) || errors.As(err, &record) || errors.As(err, &alert) ||
		errors.As(err, &authority) || errors.As(err, &hostname) || errors.As(err, &invalid)
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isDNSError(err error) bool {
	var dns *net.DNSError
	return errors.As(err, &dns)
}

func isNetworkError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
}
