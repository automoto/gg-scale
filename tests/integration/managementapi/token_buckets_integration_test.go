//go:build integration

package managementapi_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/ratelimit"
)

func serveToken(h http.Handler, token string) int {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestTokenBuckets_should_share_the_ip_failure_bucket(t *testing.T) {
	// Arrange
	f := newFixture(t)
	d := managementtoken.Deps{
		Pool:                  f.pool,
		RBAC:                  f.authz,
		Limiter:               ratelimit.NewCacheLimiter(memory.New()),
		TokenRatePerSecond:    1000,
		TokenBurst:            1000,
		AuthFailuresPerMinute: 1,
		AuthFailureBurst:      1,
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	serveToken(managementtoken.Middleware(d, "mcp")(ok), "ggm_wrong")

	// Act
	code := serveToken(managementtoken.Middleware(d, "api")(ok), "ggm_wrong")

	// Assert
	assert.Equal(t, http.StatusTooManyRequests, code)
}
