package agones_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/automoto/gg-scale/internal/fleet"
)

// clusterOf is a fake cluster that answers each request with h.
func clusterOf(t *testing.T, h http.HandlerFunc) *cluster {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return &cluster{srv: srv}
}

// A body that trickles, one byte at a time, ends at the total time limit of
// the plugin, before the longer deadline of the caller.
func TestConnection_call_should_end_at_the_total_time_limit_when_the_body_trickles(t *testing.T) {
	c := clusterOf(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"major":"`))
		for {
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			if _, err := w.Write([]byte("a")); err != nil {
				return
			}
		}
	})
	be, _ := connBackend(t)
	be.SetCallTimeForTest(300 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()

	err := be.HealthCheck(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"))

	assert.Equal(t, []any{fleet.ErrConnectionTimeout, true}, []any{classOf(err), time.Since(start) < 5*time.Second})
}

// The Kubernetes client tries a call again after a Retry-After answer, up to
// ten times. The total time limit ends these tries too.
func TestConnection_call_should_end_the_tries_after_retry_after_at_the_total_time_limit(t *testing.T) {
	c := clusterOf(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1")
		writeStatus(w, http.StatusTooManyRequests, metav1.StatusReasonTooManyRequests)
	})
	be, _ := connBackend(t)
	be.SetCallTimeForTest(1500 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	start := time.Now()

	_, err := be.Status(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "tenant-ns/gs-1")

	assert.Equal(t, []any{true, true}, []any{err != nil, time.Since(start) < 5*time.Second})
}

// A watch is not a call with an end: the total time limit does not cut it.
func TestWatch_with_a_connection_should_not_end_at_the_total_time_limit(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	be.SetCallTimeForTest(200 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ch, err := be.Watch(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "tenant-ns/gs-1")
	require.NoError(t, err)
	<-ch

	closed := closedBefore(ch, ctxWithTimeout(t, time.Second))

	assert.False(t, closed, "the watch ended at the total time limit of a call")
}

func ctxWithTimeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}
