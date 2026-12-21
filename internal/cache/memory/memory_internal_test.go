package memory

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStoreSweep_removes_expired_live_slot_counters(t *testing.T) {
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	store := New()
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	store.now = func() time.Time { return now }

	acquired, _, err := store.AcquireSlot(context.Background(), "player", 2, time.Second)
	require.NoError(t, err)
	require.True(t, acquired)
	now = now.Add(2 * time.Second)

	store.sweep()

	_, exists := store.shardFor("player").slots["player"]
	assert.False(t, exists)
}

// spendCodeMailBucket empties a bucket shaped like the code-mail limit: 60
// tokens that refill at one a minute.
func spendCodeMailBucket(t *testing.T, store *Store, key string) {
	t.Helper()
	for range 60 {
		ok, _, err := store.TokenBucket(context.Background(), key, 60, 60.0/3600, 1)
		require.NoError(t, err)
		require.True(t, ok)
	}
}

func TestStoreSweep_should_not_refill_a_slow_bucket_early(t *testing.T) {
	// Arrange
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	store := New()
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	store.now = func() time.Time { return now }
	spendCodeMailBucket(t, store, "mail")
	now = now.Add(11*time.Minute + 30*time.Second)
	store.sweep()

	// Act
	allowed := 0
	for range 60 {
		ok, _, err := store.TokenBucket(context.Background(), "mail", 60, 60.0/3600, 1)
		require.NoError(t, err)
		if ok {
			allowed++
		}
	}

	// Assert: 11.5 idle minutes give back 11 tokens, not a new bucket of 60.
	assert.Equal(t, 11, allowed)
}

func TestStoreSweep_should_remove_an_idle_bucket_that_is_full_again(t *testing.T) {
	// Arrange
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	store := New()
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	store.now = func() time.Time { return now }
	spendCodeMailBucket(t, store, "mail")
	now = now.Add(61 * time.Minute)

	// Act
	store.sweep()

	// Assert
	_, exists := store.shardFor("mail").buckets["mail"]
	assert.False(t, exists)
}

func TestStoreConcurrentTokenBucket_never_spends_past_capacity(t *testing.T) {
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	store := New()
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	store.now = func() time.Time { return now }
	const (
		callers  = 2_000
		capacity = 137
	)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var allowed atomic.Int64
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, _, err := store.TokenBucket(context.Background(), "one-bucket", capacity, 1, 1)
			if err == nil && ok {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int64(capacity), allowed.Load())
}

func TestStoreConcurrentSlots_never_admit_past_limit(t *testing.T) {
	store := New()
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	const (
		callers = 2_000
		limit   = 113
	)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var allowed atomic.Int64
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, _, err := store.AcquireSlot(context.Background(), "one-slot", limit, time.Hour)
			if err == nil && ok {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int64(limit), allowed.Load())
}

func TestStoreSweep_reclaims_high_cardinality_expired_entries(t *testing.T) {
	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	store := New()
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	store.now = func() time.Time { return now }
	const keys = 20_000

	for i := range keys {
		key := fmt.Sprintf("key:%d", i)
		require.NoError(t, store.Set(context.Background(), key, []byte("value"), time.Second))
		acquired, _, err := store.AcquireSlot(context.Background(), key, 1, time.Second)
		require.NoError(t, err)
		require.True(t, acquired)
	}
	now = now.Add(2 * time.Second)

	store.sweep()

	remaining := 0
	for i := range store.shards {
		remaining += len(store.shards[i].kv) + len(store.shards[i].slots)
	}
	assert.Zero(t, remaining)
}
