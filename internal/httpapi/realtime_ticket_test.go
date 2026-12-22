package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/ratelimit"
)

func TestRealtimeRoute_should_refuse_a_ticket_before_the_lookup_when_the_address_is_over_the_unknown_key_budget(t *testing.T) {
	// Arrange: the Deps have no Pool, so a ticket lookup panics.
	store := memory.New()
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	lim := ratelimit.NewCacheLimiter(store)
	req := httptest.NewRequest(http.MethodGet, "/v1/ws?ticket=wrong-ticket", nil)
	budget := ratelimit.NewBadKeyLimiter(lim, nil, prometheus.NewRegistry())
	for range int(ratelimit.BadKeyBurst) {
		budget.Fail(req)
	}
	route := realtimeRoute(Deps{Limiter: lim}, http.NotFoundHandler(), prometheus.NewRegistry())
	rec := httptest.NewRecorder()

	// Act
	require.NotPanics(t, func() { route.ServeHTTP(rec, req) }, "the ticket lookup must not run")

	// Assert
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
}
