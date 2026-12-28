package ratelimit

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// acquireOnSecondServer opens one connection on server a and then one on
// server b, against one shared ceiling.
func acquireOnSecondServer(t *testing.T, ceiling int64) CapDecision {
	t.Helper()
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	store := newRegionGrantStore(&now)
	a := newRegionHolder(t, store, "app-a/boot-1", &now)
	b := newRegionHolder(t, store, "app-b/boot-1", &now)
	caps := CapLimits{Sustained: ceiling, Ceiling: ceiling}
	admit(t, a, caps, 1)
	decision, err := b.Acquire(context.Background(), regionTenant, caps)
	require.NoError(t, err)
	return decision
}

func TestLeasedConnectionCap_should_admit_on_the_second_server_when_one_of_32_connections_is_open(t *testing.T) {
	decision := acquireOnSecondServer(t, 32)

	assert.True(t, decision.Allowed, "refused with reason %q while 1 of 32 connections is open", decision.Reason)
}

func TestLeasedConnectionCap_control_should_admit_on_the_second_server_when_the_ceiling_is_above_one_block(t *testing.T) {
	decision := acquireOnSecondServer(t, 64)

	assert.True(t, decision.Allowed)
}

// stalledStore answers only when the operation timeout of the cap ends.
type stalledStore struct{}

func (stalledStore) Sync(ctx context.Context, _ grantRequest) (grantResult, error) {
	<-ctx.Done()
	return grantResult{}, ctx.Err()
}
func (stalledStore) Renew(ctx context.Context, _ grantRenewRequest) (map[int64]struct{}, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (stalledStore) Release(ctx context.Context, _ grantRelease) error {
	<-ctx.Done()
	return ctx.Err()
}

// slowestHandshake starts n handshakes of one tenant at the same time and
// gives the longest wait.
func slowestHandshake(n int) time.Duration {
	c := newLeasedConnectionCap(stalledStore{}, nil, leasedCapOptions{RenewInterval: -1, OperationTimeout: 100 * time.Millisecond})
	var wg sync.WaitGroup
	start := time.Now()
	for range n {
		wg.Go(func() {
			_, _ = c.Acquire(context.Background(), regionTenant, CapLimits{Sustained: 2500, Ceiling: 5000})
		})
	}
	wg.Wait()
	return time.Since(start)
}

func TestLeasedConnectionCap_should_answer_each_handshake_in_about_one_timeout_when_the_store_stalls(t *testing.T) {
	took := slowestHandshake(20)

	assert.Less(t, took, 500*time.Millisecond, "20 handshakes of one tenant waited for each other")
}

func TestLeasedConnectionCap_control_should_answer_one_handshake_in_one_timeout(t *testing.T) {
	took := slowestHandshake(1)

	assert.Less(t, took, 500*time.Millisecond)
}
