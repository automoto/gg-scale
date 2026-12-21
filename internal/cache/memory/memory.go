// Package memory implements the process-local cache.Store used by every
// deployment. Shared coordination belongs in PostgreSQL.
package memory

import (
	"context"
	"hash/maphash"
	"sync"
	"time"

	"github.com/automoto/gg-scale/internal/cache"
)

// bucket keeps the capacity and the refill rate of the last call, so that
// sweep can tell when the bucket is full again.
type bucket struct {
	tokens   float64
	last     time.Time
	capacity float64
	rate     float64
}

type slot struct {
	count   int64
	expires time.Time
}

type kvEntry struct {
	value   []byte
	expires time.Time
}

type shard struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	slots   map[string]*slot
	kv      map[string]*kvEntry
}

// Store is a sharded in-memory implementation of cache.Store.
type Store struct {
	shards    [shardCount]shard
	shardSeed maphash.Seed
	now       func() time.Time

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// sweepInterval is how often the janitor wakes to evict idle/expired keys.
// Short enough that a churning rate-limiter doesn't accumulate memory;
// long enough that the sweep overhead is invisible.
const sweepInterval = time.Minute
const shardCount = 32

// New returns a fresh in-memory Store with a background janitor that
// reclaims expired kv entries, stale slots, and idle rate-limit buckets.
// The janitor exits on Close.
func New() *Store {
	s := &Store{
		shardSeed: maphash.MakeSeed(),
		now:       time.Now,
		stop:      make(chan struct{}),
	}
	for i := range s.shards {
		s.shards[i].buckets = make(map[string]*bucket)
		s.shards[i].slots = make(map[string]*slot)
		s.shards[i].kv = make(map[string]*kvEntry)
	}
	s.wg.Add(1)
	go s.janitor(sweepInterval)
	return s
}

// janitor sweeps every interval until Close. Sharding bounds each critical
// section so cleanup does not stop unrelated cache keys.
func (s *Store) janitor(interval time.Duration) {
	defer s.wg.Done()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.sweep()
		}
	}
}

// sweep removes:
//   - kv entries past their expiry
//   - slot entries past their expiry (a live holder refreshes before expiry)
//   - buckets that were not touched in 10× the sweep interval and that are
//     full again by now. The next request makes a new full bucket, so a
//     bucket that is not full yet must stay: a slow bucket (one token a
//     minute) would otherwise come back full after 10 idle minutes.
func (s *Store) sweep() {
	now := s.now()
	idleCutoff := now.Add(-10 * sweepInterval)

	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		for k, e := range sh.kv {
			if !e.expires.IsZero() && e.expires.Before(now) {
				delete(sh.kv, k)
			}
		}
		for k, sl := range sh.slots {
			if sl.expires.Before(now) {
				delete(sh.slots, k)
			}
		}
		for k, b := range sh.buckets {
			if b.last.Before(idleCutoff) && b.tokens+now.Sub(b.last).Seconds()*b.rate >= b.capacity {
				delete(sh.buckets, k)
			}
		}
		sh.mu.Unlock()
	}
}

// TokenBucket implements cache.Store.
func (s *Store) TokenBucket(_ context.Context, key string, capacity, refillPerSec, cost float64) (bool, time.Duration, error) {
	if refillPerSec <= 0 {
		return false, time.Second, nil
	}
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	now := s.now()
	b, ok := sh.buckets[key]
	if !ok {
		b = &bucket{tokens: capacity, last: now}
		sh.buckets[key] = b
	}

	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = min(capacity, b.tokens+elapsed*refillPerSec)
	}
	b.last = now
	b.capacity, b.rate = capacity, refillPerSec

	if b.tokens < cost {
		missing := cost - b.tokens
		retry := time.Duration(missing / refillPerSec * float64(time.Second))
		return false, retry, nil
	}
	// min(capacity, ...) caps a refund (negative cost) so a credited token can
	// never lift the bucket above its burst; a no-op for the normal cost>=0 path.
	b.tokens = min(capacity, b.tokens-cost)
	return true, 0, nil
}

// AcquireSlot implements cache.Store.
func (s *Store) AcquireSlot(_ context.Context, key string, limit int64, ttl time.Duration) (bool, int64, error) {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	now := s.now()
	sl, ok := sh.slots[key]
	if !ok || sl.expires.Before(now) {
		sl = &slot{}
		sh.slots[key] = sl
	}

	if sl.count+1 > limit {
		return false, limit, nil
	}
	sl.count++
	sl.expires = now.Add(ttl)
	return true, sl.count, nil
}

// ReleaseSlot implements cache.Store.
func (s *Store) ReleaseSlot(_ context.Context, key string) error {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if sl, ok := sh.slots[key]; ok && sl.count > 0 {
		sl.count--
	}
	return nil
}

// RefreshSlot implements cache.Store.
func (s *Store) RefreshSlot(_ context.Context, key string, ttl time.Duration) error {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if sl, ok := sh.slots[key]; ok {
		sl.expires = s.now().Add(ttl)
	}
	return nil
}

// Get implements cache.Store.
func (s *Store) Get(_ context.Context, key string) ([]byte, error) {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	e, ok := sh.kv[key]
	if !ok {
		return nil, cache.ErrNotFound
	}
	if !e.expires.IsZero() && e.expires.Before(s.now()) {
		delete(sh.kv, key)
		return nil, cache.ErrNotFound
	}
	out := make([]byte, len(e.value))
	copy(out, e.value)
	return out, nil
}

// Set implements cache.Store.
func (s *Store) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	stored := make([]byte, len(value))
	copy(stored, value)

	e := &kvEntry{value: stored}
	if ttl > 0 {
		e.expires = s.now().Add(ttl)
	}
	sh.kv[key] = e
	return nil
}

// Delete implements cache.Store.
func (s *Store) Delete(_ context.Context, key string) error {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	delete(sh.buckets, key)
	delete(sh.slots, key)
	delete(sh.kv, key)
	return nil
}

// Close implements cache.Store. Stops the background janitor; calling
// Close twice is safe (the underlying channel close is once-guarded).
func (s *Store) Close(_ context.Context) error {
	s.stopOnce.Do(func() { close(s.stop) })
	s.wg.Wait()
	return nil
}

func (s *Store) shardFor(key string) *shard {
	return &s.shards[maphash.String(s.shardSeed, key)%shardCount]
}
