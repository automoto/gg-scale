//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/cache"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/realtime"
	"github.com/automoto/gg-scale/internal/tenant"
)

// The tests in this file replay counterexamples from the Quint model in
// specs/quint/credential_budget.qnt. All requests of a test come from one
// source address.

// The points where a budget test can hold a request.
const (
	// The database key lookup returned and its result did not go back yet.
	budgetAfterLookup = "looked"
	// The store call that gives a token back to a bucket did not start yet.
	budgetAtRefund = "refund"
	// The handler of the request returned. No request waits here.
	budgetAtEnd = "end"
)

// budgetEvent tells a test that a request is at a point. The request waits
// there until the test closes release. release is nil at budgetAtEnd.
type budgetEvent struct {
	point   string
	release chan struct{}
}

// budgetServer is the API with the key cache and the limit on unknown keys,
// as the server builds them.
type budgetServer struct {
	srv    *httptest.Server
	holdAt map[string]bool
	events chan budgetEvent
	stop   chan struct{}
	// keyLookups counts the statements that read api_keys.
	keyLookups atomic.Int64
	// ticketLookups counts the statements on realtime_tickets.
	ticketLookups atomic.Int64
}

// budgetStore holds a request before it gives a token back to a bucket.
type budgetStore struct {
	cache.Store
	b *budgetServer
}

func (s budgetStore) TokenBucket(ctx context.Context, key string, capacity, refillPerSec, cost float64) (bool, time.Duration, error) {
	if cost < 0 {
		s.b.hold(ctx, budgetAtRefund)
	}
	return s.Store.TokenBucket(ctx, key, capacity, refillPerSec, cost)
}

// TraceQueryStart counts the lookups that the server sends to the database.
func (b *budgetServer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "FROM api_keys") {
		b.keyLookups.Add(1)
	}
	if strings.Contains(data.SQL, "realtime_tickets") {
		b.ticketLookups.Add(1)
	}
	return ctx
}

func (b *budgetServer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// newBudgetServer builds the server. A request waits at each point in holdAt
// until the test releases it, its client leaves, or the test ends.
func newBudgetServer(t *testing.T, c *cluster, holdAt ...string) *budgetServer {
	t.Helper()
	b := &budgetServer{
		holdAt: map[string]bool{},
		events: make(chan budgetEvent, 4096),
		stop:   make(chan struct{}),
	}
	for _, point := range holdAt {
		b.holdAt[point] = true
	}

	cfg := c.appPool.Config()
	cfg.ConnConfig.Tracer = b
	traced, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	pool := db.NewPool(traced)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)

	inner := tenant.NewSQLLookup(traced)
	keys := tenant.NewKeyCache(func(ctx context.Context, hash []byte) (*tenant.APIKey, error) {
		key, err := inner(ctx, hash)
		b.hold(ctx, budgetAfterLookup)
		if ctx.Err() != nil {
			// The client left while the request waited. The database did
			// the lookup and the answer is lost, as it is when the context
			// ends while the statement runs.
			return nil, ctx.Err()
		}
		return key, err
	}, time.Hour, tenant.APIKeyCacheMaxEntries)
	router := httpapi.NewRouter(httpapi.Deps{
		Version:     "v1",
		Commit:      "test",
		Pool:        pool,
		Lookup:      keys.Lookup,
		APIKeyCache: keys,
		Limiter:     ratelimit.NewCacheLimiter(budgetStore{Store: c.cache, b: b}),
		Signer:      newTestSigner(t),
		Cache:       c.cache,
		RBAC:        authorizer,
		Hub:         realtime.NewHub(),
	})
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		router.ServeHTTP(w, r)
		b.report(budgetEvent{point: budgetAtEnd})
	}))
	t.Cleanup(b.srv.Close)
	// This runs before the server closes, so no request waits at a point then.
	t.Cleanup(func() { close(b.stop) })
	return b
}

func (b *budgetServer) report(ev budgetEvent) {
	select {
	case b.events <- ev:
	case <-b.stop:
	}
}

// hold reports that a request is at point, and waits there.
func (b *budgetServer) hold(ctx context.Context, point string) {
	if !b.holdAt[point] {
		return
	}
	release := make(chan struct{})
	b.report(budgetEvent{point: point, release: release})
	select {
	case <-release:
	case <-ctx.Done():
	case <-b.stop:
	}
}

// next returns the next point that a request came to.
func (b *budgetServer) next(t *testing.T) budgetEvent {
	t.Helper()
	select {
	case ev := <-b.events:
		return ev
	case <-time.After(30 * time.Second):
		require.FailNow(t, "no request moved")
		return budgetEvent{}
	}
}

// toEnd lets the one request that can move run until its handler returns.
func (b *budgetServer) toEnd(t *testing.T) {
	t.Helper()
	for ev := b.next(t); ev.point != budgetAtEnd; ev = b.next(t) {
		close(ev.release)
	}
}

// firstPoints waits until each of n requests waits at a point or is at its
// end. It returns the requests that wait.
func (b *budgetServer) firstPoints(t *testing.T, n int) []chan struct{} {
	t.Helper()
	var waiting []chan struct{}
	for range n {
		if ev := b.next(t); ev.release != nil {
			waiting = append(waiting, ev.release)
		}
	}
	return waiting
}

// send makes one API request with the key and returns the status. The status
// is 0 when the client left before the answer.
func (b *budgetServer) send(ctx context.Context, key string) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.srv.URL+"/v1/config", nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// unknownLookupBudget is the most lookups that the rule permits since start:
// the bucket, and the tokens that the refill rate gave back.
func unknownLookupBudget(start time.Time) int64 {
	return int64(ratelimit.BadKeyBurst + ratelimit.BadKeyRate*time.Since(start).Seconds() + 1)
}

func TestBadKeyBudget_should_hold_for_unknown_keys_that_arrive_at_the_same_time(t *testing.T) {
	t.Skip("known gap: each unknown API key that is in flight while the bucket has a token gets a " +
		"database lookup, so the lookups from one address go above the budget. See specs/quint/README.md.")

	c := startCluster(t)
	b := newBudgetServer(t, c, budgetAfterLookup)
	const requests = 3 * int(ratelimit.BadKeyBurst)
	start := time.Now()

	for i := range requests {
		go b.send(t.Context(), fmt.Sprintf("unknown-key-%d", i))
	}
	// No charge can arrive before each request is past the check.
	waiting := b.firstPoints(t, requests)
	for _, release := range waiting {
		close(release)
	}

	assert.LessOrEqual(t, b.keyLookups.Load(), unknownLookupBudget(start))
}

func TestBadKeyBudget_should_hold_when_a_charge_arrives_during_the_check_of_another_request(t *testing.T) {
	t.Skip("known gap: the charge for an unknown API key is lost when the check of another request " +
		"holds the last token, so two requests in flight get lookups with no limit. See specs/quint/README.md.")

	c := startCluster(t)
	b := newBudgetServer(t, c, budgetAtRefund, budgetAfterLookup)
	const requests = 3 * int(ratelimit.BadKeyBurst)
	start := time.Now()

	// The request before waits with the result of its lookup.
	var before chan struct{}
	for i := range requests {
		go b.send(t.Context(), fmt.Sprintf("unknown-key-%d", i))
		ev := b.next(t)
		if before != nil {
			// The charge of the request before arrives while this request
			// is in its check.
			close(before)
			b.toEnd(t)
		}
		for ev.point == budgetAtRefund {
			close(ev.release)
			ev = b.next(t)
		}
		before = ev.release
	}
	if before != nil {
		close(before)
	}

	assert.LessOrEqual(t, b.keyLookups.Load(), unknownLookupBudget(start))
}

func TestBadKeyBudget_should_hold_when_the_client_leaves_during_the_lookup(t *testing.T) {
	t.Skip("known gap: a key lookup that ends in an error is not charged, so a client that leaves " +
		"during the lookup gets lookups with no limit. See specs/quint/README.md.")

	c := startCluster(t)
	b := newBudgetServer(t, c, budgetAfterLookup)
	const requests = 2 * int(ratelimit.BadKeyBurst)
	start := time.Now()

	for i := range requests {
		ctx, cancel := context.WithCancel(t.Context())
		go b.send(ctx, fmt.Sprintf("unknown-key-%d", i))
		if ev := b.next(t); ev.point == budgetAfterLookup {
			// The client closes its connection before the answer of the
			// database is back. The lookup ends in an error.
			cancel()
			b.toEnd(t)
		}
		cancel()
	}

	assert.LessOrEqual(t, b.keyLookups.Load(), unknownLookupBudget(start))
}

func TestBadKeyBudget_should_not_refuse_a_valid_key_when_its_address_sent_no_unknown_key(t *testing.T) {
	t.Skip("known gap: the check of the unknown-key budget takes a token for a moment, so a valid key " +
		"gets 429 when more valid requests of its address than the budget are in the check. See specs/quint/README.md.")

	c := startCluster(t)
	const key = "valid-key-in-flight"
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, key)
	b := newBudgetServer(t, c, budgetAtRefund)
	const requests = int(ratelimit.BadKeyBurst) + 1
	statuses := make(chan int, requests)

	for range requests {
		go func() { statuses <- b.send(t.Context(), key) }()
	}
	waiting := b.firstPoints(t, requests)
	for _, release := range waiting {
		close(release)
	}
	refused := 0
	for range requests {
		if <-statuses == http.StatusTooManyRequests {
			refused++
		}
	}

	assert.Zero(t, refused)
}

func TestRealtimeTicket_should_limit_the_lookups_for_unknown_tickets_from_one_address(t *testing.T) {
	t.Skip("known gap: no limit runs before the lookup of a realtime ticket, so each unknown ticket " +
		"from one address gets a database lookup. See specs/quint/README.md.")

	c := startCluster(t)
	b := newBudgetServer(t, c)
	const requests = 2 * int(ratelimit.BadKeyBurst)
	start := time.Now()

	for i := range requests {
		resp, err := http.Get(fmt.Sprintf("%s/v1/ws?ticket=unknown-ticket-%d", b.srv.URL, i))
		require.NoError(t, err)
		resp.Body.Close()
	}

	assert.LessOrEqual(t, b.ticketLookups.Load(), unknownLookupBudget(start))
}
