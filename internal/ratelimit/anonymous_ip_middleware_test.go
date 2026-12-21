package ratelimit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/tenant"
)

// newAnonymousHandler limits with a real bucket store that does not refill
// during a test.
func newAnonymousHandler(t *testing.T, burst float64) http.Handler {
	t.Helper()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	limits := ratelimit.Limits{RatePerSecond: 0.001, Burst: burst}
	return ratelimit.NewAnonymousIPLimiter(ratelimit.NewCacheLimiter(store), limits, nil, prometheus.NewRegistry())(nopHandler())
}

func TestAnonymousIPLimiter_should_refuse_the_request_over_the_burst(t *testing.T) {
	h := newAnonymousHandler(t, 2)
	key := publishableKey(7, tenant.Tier0)

	codes := statuses(h, tokenReq("203.0.113.7:50000", key), tokenReq("203.0.113.7:50001", key), tokenReq("203.0.113.7:50002", key))

	assert.Equal(t, []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests}, codes)
}

func TestAnonymousIPLimiter_should_give_another_tenant_its_own_bucket(t *testing.T) {
	h := newAnonymousHandler(t, 1)

	codes := statuses(h,
		tokenReq("203.0.113.7:50000", publishableKey(1, tenant.Tier0)),
		tokenReq("203.0.113.7:50001", publishableKey(2, tenant.Tier0)))

	assert.Equal(t, []int{http.StatusOK, http.StatusOK}, codes)
}

func TestAnonymousIPLimiter_should_not_limit_a_secret_key(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: false, RetryAfter: time.Minute}}
	h := ratelimit.NewAnonymousIPLimiter(lim, ratelimit.Limits{RatePerSecond: 2, Burst: 50}, nil, prometheus.NewRegistry())(nopHandler())

	codes := statuses(h, tokenReq("203.0.113.7:50000", secretKey))

	assert.Equal(t, []any{[]int{http.StatusOK}, 0}, []any{codes, len(lim.keys)})
}

func TestAnonymousIPLimiter_should_not_limit_when_the_rate_is_zero(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: false, RetryAfter: time.Minute}}
	h := ratelimit.NewAnonymousIPLimiter(lim, ratelimit.Limits{Burst: 50}, nil, prometheus.NewRegistry())(nopHandler())

	codes := statuses(h, tokenReq("203.0.113.7:50000", publishableKey(7, tenant.Tier0)))

	assert.Equal(t, []any{[]int{http.StatusOK}, 0}, []any{codes, len(lim.keys)})
}

func TestAnonymousIPLimiter_should_use_its_own_bucket_with_the_given_limits(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: true}}
	h := ratelimit.NewAnonymousIPLimiter(lim, ratelimit.Limits{RatePerSecond: 2, Burst: 50}, nil, prometheus.NewRegistry())(nopHandler())

	statuses(h, tokenReq("203.0.113.7:50000", publishableKey(7, tenant.Tier3)))

	assert.Equal(t, []any{[]string{"ratelimit:ip:anonymous:7:203.0.113.7"}, []float64{2}, []float64{50}},
		[]any{lim.keys, lim.rates, lim.bursts})
}

func TestAnonymousIPLimiter_should_count_the_refusal_under_the_anonymous_class(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: false, RetryAfter: 30 * time.Second}}
	reg := prometheus.NewRegistry()
	h := ratelimit.NewAnonymousIPLimiter(lim, ratelimit.Limits{RatePerSecond: 2, Burst: 50}, nil, reg)(nopHandler())
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, tokenReq("203.0.113.7:50000", publishableKey(7, tenant.Tier0)))

	assert.Equal(t, []any{http.StatusTooManyRequests, "30"}, []any{rr.Code, rr.Header().Get("Retry-After")})
	assert.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP ggscale_ratelimit_ip_throttled_total Auth requests throttled by the per-IP rate limiters.
# TYPE ggscale_ratelimit_ip_throttled_total counter
ggscale_ratelimit_ip_throttled_total{route_class="anonymous"} 1
`), "ggscale_ratelimit_ip_throttled_total"))
}
