package matchmaker_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/matchmaker"
)

// claimSpy has no tickets. It records each claim, and hold keeps a claim open.
type claimSpy struct {
	matchmaker.Queue
	mu     sync.Mutex
	ready  []matchmaker.Bucket
	claims map[matchmaker.Bucket]int
	hold   func(context.Context, matchmaker.Bucket)
}

func (q *claimSpy) ListReadyBuckets(context.Context) ([]matchmaker.Bucket, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]matchmaker.Bucket(nil), q.ready...), nil
}

func (q *claimSpy) ListWaiting(ctx context.Context, b matchmaker.Bucket, _ int) ([]*matchmaker.Ticket, error) {
	q.mu.Lock()
	q.claims[b]++
	q.mu.Unlock()
	q.hold(ctx, b)
	return nil, ctx.Err()
}

func (q *claimSpy) claimed() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.claims)
}

func tenantBuckets(tenant int64, modes ...string) []matchmaker.Bucket {
	var out []matchmaker.Bucket
	for _, m := range modes {
		out = append(out, matchmaker.Bucket{TenantID: tenant, ProjectID: tenant, GameMode: m, Mode: matchmaker.ModeMatchOnly})
	}
	return out
}

func TestWorker_should_keep_a_consumer_free_when_one_tenant_has_many_slow_buckets(t *testing.T) {
	quiet := tenantBuckets(2, "duel")[0]
	q := &claimSpy{ready: tenantBuckets(1, "a", "b", "c", "d"), claims: map[matchmaker.Bucket]int{}}
	q.hold = func(ctx context.Context, b matchmaker.Bucket) {
		if b != quiet {
			<-ctx.Done()
		}
	}
	runWorker(t, matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{WorkerCount: 3, Interval: 20 * time.Millisecond}))
	time.Sleep(200 * time.Millisecond) // The busy tenant takes all consumers that it can get.
	q.mu.Lock()
	q.ready = append(q.ready, quiet)
	q.mu.Unlock()

	assert.Eventually(t, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.claims[quiet] > 0
	}, 3*time.Second, 10*time.Millisecond)
}

// The next scan is an hour away, so a bucket over the share must not wait for it.
func TestWorker_should_process_each_bucket_of_one_tenant_after_one_scan(t *testing.T) {
	q := &claimSpy{ready: tenantBuckets(1, "a", "b", "c", "d", "e", "f"), claims: map[matchmaker.Bucket]int{}}
	q.hold = func(context.Context, matchmaker.Bucket) { time.Sleep(20 * time.Millisecond) }
	runWorker(t, matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{WorkerCount: 2, Interval: time.Hour}))

	assert.Eventually(t, func() bool { return q.claimed() == 6 }, 3*time.Second, 10*time.Millisecond)
}

// A search of a large queue can take long, and each new ticket starts one. One
// tenant must not keep the processor busy with it.
func TestWorker_should_rest_after_a_long_search(t *testing.T) {
	busy, quiet := tenantBuckets(1, "busy")[0], tenantBuckets(2, "duel")[0]
	q := &claimSpy{ready: []matchmaker.Bucket{busy, quiet}, claims: map[matchmaker.Bucket]int{}}
	q.hold = func(_ context.Context, b matchmaker.Bucket) {
		if b == busy {
			time.Sleep(50 * time.Millisecond)
		}
	}
	runWorker(t, matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{WorkerCount: 1, Interval: 5 * time.Millisecond}))

	time.Sleep(1500 * time.Millisecond)

	q.mu.Lock()
	defer q.mu.Unlock()
	assert.LessOrEqual(t, q.claims[busy], 7, "one search of 50 ms, then 200 ms of rest")
	assert.GreaterOrEqual(t, q.claims[busy], 3, "a ticket that arrives in the rest is seen after it")
	assert.Greater(t, q.claims[quiet], 30, "the worker is free for others in the rest")
}
