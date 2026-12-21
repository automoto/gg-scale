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

var secretKey = tenant.APIKey{ID: 1, TenantID: 7, Tier: tenant.Tier0, Type: tenant.KeyTypeSecret}

// newCodeMailHandler limits with a real bucket store.
func newCodeMailHandler(t *testing.T, maxPerHour int) http.Handler {
	t.Helper()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return ratelimit.NewCodeMailIPLimiter(ratelimit.NewCacheLimiter(store), maxPerHour, nil, prometheus.NewRegistry())(nopHandler())
}

// statuses sends each request to h and returns the status codes.
func statuses(h http.Handler, reqs ...*http.Request) []int {
	codes := make([]int, 0, len(reqs))
	for _, r := range reqs {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		codes = append(codes, rr.Code)
	}
	return codes
}

func TestCodeMailIPLimiter_should_refuse_the_request_over_the_hourly_limit(t *testing.T) {
	h := newCodeMailHandler(t, 2)
	key := publishableKey(7, tenant.Tier0)

	codes := statuses(h, tokenReq("203.0.113.7:50000", key), tokenReq("203.0.113.7:50001", key), tokenReq("203.0.113.7:50002", key))

	assert.Equal(t, []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests}, codes)
}

func TestCodeMailIPLimiter_should_share_one_bucket_between_tenants(t *testing.T) {
	h := newCodeMailHandler(t, 1)

	codes := statuses(h,
		tokenReq("203.0.113.7:50000", publishableKey(1, tenant.Tier0)),
		tokenReq("203.0.113.7:50001", publishableKey(2, tenant.Tier3)))

	assert.Equal(t, []int{http.StatusOK, http.StatusTooManyRequests}, codes)
}

func TestCodeMailIPLimiter_should_use_a_bucket_for_each_source_address(t *testing.T) {
	h := newCodeMailHandler(t, 1)
	key := publishableKey(7, tenant.Tier0)

	codes := statuses(h, tokenReq("203.0.113.7:50000", key), tokenReq("203.0.113.8:50000", key))

	assert.Equal(t, []int{http.StatusOK, http.StatusOK}, codes)
}

func TestCodeMailIPLimiter_should_not_limit_a_secret_key(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: false, RetryAfter: time.Minute}}
	h := ratelimit.NewCodeMailIPLimiter(lim, 1, nil, prometheus.NewRegistry())(nopHandler())

	codes := statuses(h, tokenReq("203.0.113.7:50000", secretKey))

	assert.Equal(t, []any{[]int{http.StatusOK}, 0}, []any{codes, len(lim.keys)})
}

func TestCodeMailIPLimiter_should_not_limit_when_the_setting_is_zero(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: false, RetryAfter: time.Minute}}
	h := ratelimit.NewCodeMailIPLimiter(lim, 0, nil, prometheus.NewRegistry())(nopHandler())

	codes := statuses(h, tokenReq("203.0.113.7:50000", publishableKey(7, tenant.Tier0)))

	assert.Equal(t, []any{[]int{http.StatusOK}, 0}, []any{codes, len(lim.keys)})
}

func TestCodeMailIPLimiter_should_return_500_without_an_api_key(t *testing.T) {
	h := newCodeMailHandler(t, 1)
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/signup", nil)

	codes := statuses(h, req)

	assert.Equal(t, []int{http.StatusInternalServerError}, codes)
}

func TestCodeMailIPLimiter_should_fill_the_bucket_at_the_hourly_rate(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: true}}
	h := ratelimit.NewCodeMailIPLimiter(lim, 60, nil, prometheus.NewRegistry())(nopHandler())

	statuses(h, tokenReq("203.0.113.7:50000", publishableKey(7, tenant.Tier0)))

	assert.Equal(t, [][]float64{{60.0 / 3600}, {60}}, [][]float64{lim.rates, lim.bursts})
}

func TestCodeMailIPLimiter_should_answer_with_the_auth_429_and_count_the_code_mail_class(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: false, RetryAfter: 30 * time.Second}}
	reg := prometheus.NewRegistry()
	h := ratelimit.NewCodeMailIPLimiter(lim, 1, nil, reg)(nopHandler())
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, tokenReq("203.0.113.7:50000", publishableKey(7, tenant.Tier0)))

	assert.Equal(t, []any{http.StatusTooManyRequests, "30", `{"error":"rate_limit_exceeded","retry_after_seconds":30}`},
		[]any{rr.Code, rr.Header().Get("Retry-After"), strings.TrimSpace(rr.Body.String())})
	assert.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP ggscale_ratelimit_ip_throttled_total Auth requests throttled by the per-IP rate limiters.
# TYPE ggscale_ratelimit_ip_throttled_total counter
ggscale_ratelimit_ip_throttled_total{route_class="code_mail"} 1
`), "ggscale_ratelimit_ip_throttled_total"))
}

func TestAllowCodeMail_should_share_one_bucket_with_the_middleware(t *testing.T) {
	// Arrange
	store := memory.New()
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	lim := ratelimit.NewCacheLimiter(store)
	key := publishableKey(7, tenant.Tier0)
	ctx := tenant.WithAPIKey(context.Background(), key)
	h := ratelimit.NewCodeMailIPLimiter(lim, 2, nil, prometheus.NewRegistry())(nopHandler())

	// Act
	first := statuses(h, tokenReq("203.0.113.7:50000", key))
	second, err := ratelimit.AllowCodeMail(ctx, lim, 2, "203.0.113.7")
	third := statuses(h, tokenReq("203.0.113.7:50001", key))
	fourth, _ := ratelimit.AllowCodeMail(ctx, lim, 2, "203.0.113.7")

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, []any{[]int{http.StatusOK}, true, []int{http.StatusTooManyRequests}, false},
		[]any{first, second.Allowed, third, fourth.Allowed})
}

func TestAllowCodeMail_should_take_no_token(t *testing.T) {
	tests := []struct {
		name       string
		key        tenant.APIKey
		maxPerHour int
	}{
		{"for_a_secret_key", secretKey, 1},
		{"when_the_setting_is_zero", publishableKey(7, tenant.Tier0), 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lim := &captureLimiter{decision: ratelimit.Decision{Allowed: false, RetryAfter: time.Minute}}

			decision, err := ratelimit.AllowCodeMail(tenant.WithAPIKey(context.Background(), tc.key), lim, tc.maxPerHour, "203.0.113.7")

			assert.Equal(t, []any{true, nil, 0}, []any{decision.Allowed, err, len(lim.keys)})
		})
	}
}

func TestAllowCodeMail_should_return_an_error_without_an_api_key(t *testing.T) {
	lim := &captureLimiter{decision: ratelimit.Decision{Allowed: true}}

	decision, err := ratelimit.AllowCodeMail(context.Background(), lim, 1, "203.0.113.7")

	assert.Equal(t, []any{false, true, 0}, []any{decision.Allowed, err != nil, len(lim.keys)})
}

func TestAllowCodeMail_should_use_one_bucket_for_each_address_group(t *testing.T) {
	tests := []struct {
		name string
		ips  []string
		want []string
	}{
		{"one_ipv6_64", []string{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9"},
			[]string{"ratelimit:ip:code_mail:2001:db8:1:2::/64", "ratelimit:ip:code_mail:2001:db8:1:2::/64"}},
		// No address is not a pass: such requests share one bucket.
		{"no_address", []string{"", ""}, []string{"ratelimit:ip:code_mail:", "ratelimit:ip:code_mail:"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lim := &captureLimiter{decision: ratelimit.Decision{Allowed: true}}
			ctx := tenant.WithAPIKey(context.Background(), publishableKey(7, tenant.Tier0))

			for _, ip := range tc.ips {
				_, _ = ratelimit.AllowCodeMail(ctx, lim, 1, ip)
			}

			assert.Equal(t, tc.want, lim.keys)
		})
	}
}
