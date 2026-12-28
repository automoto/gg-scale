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

func (q *claimSpy) ClaimBucket(ctx context.Context, b matchmaker.Bucket, _ int, _ time.Duration) (*matchmaker.Claim, error) {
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
