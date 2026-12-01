package relay

import (
	"time"

	"github.com/pion/stun/v4"
)

// CheckTLSCert runs one TURNS certificate check, as the poll loop would.
func CheckTLSCert(s *Server) {
	s.certs.check()
}

// SetIssuerClock replaces the clock an Issuer checks expiry against.
func SetIssuerClock(i *Issuer, now func() time.Time) { i.now = now }

// AuthForUsername reports whether the TURN AuthHandler accepts username for method.
func AuthForUsername(i *Issuer, username string, method stun.Method) bool {
	_, _, _, ok := i.authForUsername(username, method)
	return ok
}
