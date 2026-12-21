package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/automoto/gg-scale/internal/tenant"
)

// ProxyTrust resolves the real client IP for per-IP limiting when the server
// sits behind a reverse proxy / load balancer. Behind an LB, r.RemoteAddr is
// the proxy's address on every request, so a naive per-IP limiter collapses
// into a single global bucket. The forwarded header is honored ONLY when the
// TCP peer is inside a trusted CIDR, so a direct client can't spoof it.
type ProxyTrust struct {
	header   string
	networks []*net.IPNet
}

// NewProxyTrust builds a ProxyTrust from a header name (e.g. "CF-Connecting-IP")
// and trusted-proxy CIDRs. Returns nil when either is empty — the limiter then
// keys on the raw TCP peer, which is correct for a direct-to-internet deploy.
func NewProxyTrust(header string, cidrs []string) *ProxyTrust {
	if header == "" || len(cidrs) == 0 {
		return nil
	}
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(c); err == nil {
			nets = append(nets, n)
		}
	}
	if len(nets) == 0 {
		return nil
	}
	return &ProxyTrust{header: header, networks: nets}
}

// ClientIP returns the effective client IP: the forwarded header's real client
// when the TCP peer is a trusted proxy, otherwise the peer address. Safe to
// call on a nil ProxyTrust (returns the raw peer).
//
// Trusted proxies append the peer they received from on the right of a
// forwarded list, so the real client is the rightmost value NOT in a trusted
// CIDR. Walking right-to-left and discarding trusted hops means a client can't
// forge its bucket by prepending a value — anything it sends sits to the left
// of the trusted edge and is skipped.
//
// All lines of the header are read as one list, because a proxy can add its
// own line after the line that the client sent (HAProxy option forwardfor).
// An entry can have a port, because some proxies add one.
func (p *ProxyTrust) ClientIP(r *http.Request) string {
	host := clientIP(r.RemoteAddr)
	if p == nil {
		return host
	}
	peer := net.ParseIP(host)
	if peer == nil || !ipInAnyNet(peer, p.networks) {
		return host
	}
	parts := strings.Split(strings.Join(r.Header.Values(p.header), ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		ip := forwardedIP(strings.TrimSpace(parts[i]))
		if ip == nil || ipInAnyNet(ip, p.networks) {
			continue // malformed, or another trusted hop
		}
		return ip.String()
	}
	return host
}

// forwardedIP parses one entry of a forwarded header: an address, or an
// address with a port ("203.0.113.7:4711", "[2001:db8::7]:443"). It returns
// nil for an entry that is not an address.
func forwardedIP(entry string) net.IP {
	if ip := net.ParseIP(entry); ip != nil {
		return ip
	}
	host, _, err := net.SplitHostPort(entry)
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

func ipInAnyNet(ip net.IP, networks []*net.IPNet) bool {
	for _, n := range networks {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// AuthIPRate / AuthIPBurst are the defaults the routers mount on requests
// that submit a credential, code or token (signup, login, 2FA, password
// reset, email verify, invite and sign-up acceptance, SSO): 10 requests /
// minute / IP, burst 10. Page GETs that render a form do not spend from this
// bucket. Of the routes that need a player session, only those that handle a
// password do (email link, password change, disable, delete). Tuned to fit a
// legitimate "signup → login + a couple of retries" flow in one minute, but
// still cap a bcrypt-fishing attacker from a single source to ~2.5s of CPU
// per minute (bcryptCost=12). The bucket is in process memory, so it is per
// server process, not shared across VMs.
const (
	AuthIPRate  = 10.0 / 60.0
	AuthIPBurst = 10.0
)

// NewIPLimiter buckets per source IP, *not* per api_key. It exists so
// the bcrypt endpoints (signup, login — ~250ms of CPU per attempt) can
// be capped by RemoteAddr even when the attacker holds a valid api_key.
// Mount on the auth subgroup, after the tenant middleware but
// independently of the api-key-keyed New() limiter.
//
// Trust model: the client IP comes from trust.ClientIP(r) — the raw TCP peer
// for a direct deployment, or the forwarded header when the peer is a trusted
// proxy (see ProxyTrust). Pass a nil trust for RemoteAddr-only behavior.
// Behind a load balancer a nil/misconfigured trust makes every request share
// the proxy's IP bucket, so production deployments MUST supply a ProxyTrust.
func NewIPLimiter(lim Limiter, ratePerSecond, burst float64, trust *ProxyTrust, reg prometheus.Registerer) func(http.Handler) http.Handler {
	throttled := ipThrottledCounter(reg)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := trust.ClientIP(r)
			bucket := ipBucketKey(ip, "auth")
			decision, err := lim.Allow(r.Context(), bucket, ratePerSecond, burst)
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if !decision.Allowed {
				writeRateLimited(w, decision)
				throttled.WithLabelValues("auth").Inc()
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// TokenIPLimitsForTier returns the per-IP token-route bucket for a tier.
// These abuse ceilings are deliberately independent of the general API-key
// bucket: adding reconnect headroom to a key must not let one attacker create
// tens of thousands of anonymous players. The values retain the pre-launch
// absolute ceilings while still leaving ample room for a large shared NAT.
func TokenIPLimitsForTier(t tenant.Tier) Limits {
	switch t {
	case tenant.Tier1:
		return Limits{RatePerSecond: 100, Burst: 200}
	case tenant.Tier2:
		return Limits{RatePerSecond: 250, Burst: 500}
	case tenant.Tier3:
		return Limits{RatePerSecond: 1000, Burst: 2000}
	default:
		return Limits{RatePerSecond: 25, Burst: 50}
	}
}

// NewTokenIPLimiter buckets per (tenant, source IP) with tier-scaled
// limits. It guards the non-bcrypt auth endpoints, whose fixed per-IP
// cap was removed to honor advertised tier rates: publishable keys ship
// inside game binaries, so one source holding a key must not be able to
// burn a tenant's player quota or per-key bucket alone. Secret keys
// pass through untouched — they identify the tenant's own backend,
// which legitimately concentrates traffic on few IPs (server-side
// custom-token exchange, load harnesses) and stays accountable to the
// per-key tier bucket.
//
// limitsFor overrides the tier→limits derivation; nil means
// TokenIPLimitsForTier. Mount after the tenant middleware — a missing
// API key in context is a wiring bug and fails closed with 500. The
// ProxyTrust caveats on NewIPLimiter apply here too.
func NewTokenIPLimiter(lim Limiter, limitsFor func(tenant.Tier) Limits, trust *ProxyTrust, reg prometheus.Registerer) func(http.Handler) http.Handler {
	if limitsFor == nil {
		limitsFor = TokenIPLimitsForTier
	}
	return apiKeyIPLimiter(lim, "token", limitsFor, trust, reg)
}

// NewCodeMailIPLimiter is the code-mail limit of AllowCodeMail as a
// middleware, for the routes where each request can mail a code (signup,
// email link, password reset request, verify resend). A request spends a
// token before its handler runs, also when no mail goes out, so the answer
// does not show if an address has a player.
func NewCodeMailIPLimiter(lim Limiter, maxPerHour int, trust *ProxyTrust, reg prometheus.Registerer) func(http.Handler) http.Handler {
	throttled := ipThrottledCounter(reg)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decision, err := AllowCodeMail(r.Context(), lim, maxPerHour, trust.ClientIP(r))
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if !decision.Allowed {
				writeRateLimited(w, decision)
				throttled.WithLabelValues("code_mail").Inc()
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AllowCodeMail takes one token from the code-mail budget of the source
// address ip: maxPerHour for each address group, with a burst of the same
// size. All tenants share the bucket of an address. A maxPerHour of 0 means
// no limit, and a secret key takes no token. ctx holds the API key of the
// request; a missing key is a wiring bug and gives an error.
//
// This is the one definition of the bucket and of its limits.
// NewCodeMailIPLimiter calls it for the routes where each request can mail a
// code. A handler calls it when only some of its requests can mail one (an
// email change in a profile).
func AllowCodeMail(ctx context.Context, lim Limiter, maxPerHour int, ip string) (Decision, error) {
	if maxPerHour == 0 {
		return Decision{Allowed: true}, nil
	}
	key, ok := tenant.APIKeyFromContext(ctx)
	if !ok {
		return Decision{}, errors.New("ratelimit: no api key in the request context")
	}
	if key.Type == tenant.KeyTypeSecret {
		return Decision{Allowed: true}, nil
	}
	perHour := float64(maxPerHour)
	return lim.Allow(ctx, ipBucketKey(ip, "code_mail"), perHour/3600, perHour)
}

// NewAnonymousIPLimiter limits anonymous sign-in for each tenant and source
// address. An anonymous sign-in makes a new player with no proof, so it has
// its own budget on top of the token limiter. A rate of 0 means no limit.
// Secret keys and a missing API key are handled as in NewTokenIPLimiter.
func NewAnonymousIPLimiter(lim Limiter, limits Limits, trust *ProxyTrust, reg prometheus.Registerer) func(http.Handler) http.Handler {
	if limits.RatePerSecond == 0 {
		return unlimited
	}
	return apiKeyIPLimiter(lim, "anonymous", func(tenant.Tier) Limits { return limits }, trust, reg)
}

func unlimited(next http.Handler) http.Handler { return next }

// apiKeyIPLimiter is the body of the per-IP limiters that have a bucket for
// each tenant and source address. They run after the tenant middleware.
// routeClass names the bucket and the metric label.
func apiKeyIPLimiter(lim Limiter, routeClass string, limitsFor func(tenant.Tier) Limits, trust *ProxyTrust, reg prometheus.Registerer) func(http.Handler) http.Handler {
	throttled := ipThrottledCounter(reg)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key, ok := tenant.APIKeyFromContext(r.Context())
			if !ok {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if key.Type == tenant.KeyTypeSecret {
				next.ServeHTTP(w, r)
				return
			}
			limits := limitsFor(key.Tier)
			bucket := tenantIPBucketKey(key.TenantID, trust.ClientIP(r), routeClass)
			decision, err := lim.Allow(r.Context(), bucket, limits.RatePerSecond, limits.Burst)
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if !decision.Allowed {
				writeRateLimited(w, decision)
				throttled.WithLabelValues(routeClass).Inc()
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ipThrottledCounter registers (or reuses) the shared per-IP throttle
// counter on reg; both IP limiters report here under their route class.
func ipThrottledCounter(reg prometheus.Registerer) *prometheus.CounterVec {
	throttled := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "ggscale_ratelimit_ip_throttled_total",
			Help: "Auth requests throttled by the per-IP rate limiters.",
		},
		[]string{"route_class"},
	)
	if err := reg.Register(throttled); err != nil {
		are, ok := err.(prometheus.AlreadyRegisteredError)
		if !ok {
			panic(err)
		}
		throttled = are.ExistingCollector.(*prometheus.CounterVec)
	}
	return throttled
}

// clientIP returns the host portion of remoteAddr. Falls back to the
// raw value when SplitHostPort fails (rare — net/http always sets a
// host:port pair, but be defensive).
func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// AddressGroup returns the value that a limiter key or a failure count uses
// for a source address. An IPv4 address is its own group. An IPv6 address
// gives its /64 network, because one host can use every address in its /64.
// Text that is not an address comes back unchanged.
func AddressGroup(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr, 64).Masked().String()
}

func ipBucketKey(ip, routeClass string) string {
	return fmt.Sprintf("ratelimit:ip:%s:%s", routeClass, AddressGroup(ip))
}

// tenantIPBucketKey scopes an IP bucket to a tenant so shared NAT/CGNAT
// addresses never cross-contaminate tenants (and tier-dependent limits
// stay coherent on one bucket).
func tenantIPBucketKey(tenantID int64, ip, routeClass string) string {
	return fmt.Sprintf("ratelimit:ip:%s:%d:%s", routeClass, tenantID, AddressGroup(ip))
}
