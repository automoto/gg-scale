package matchmaker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/realtime"
)

type fakeAllocator struct {
	mu          sync.Mutex
	called      atomic.Int64
	address     string
	err         error
	gotReqs     []fleet.AllocationRequest
	gotCtxes    []context.Context
	deallocated []fleet.AllocationID
	nextID      atomic.Int64
}

func (f *fakeAllocator) Allocate(ctx context.Context, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called.Add(1)
	f.gotReqs = append(f.gotReqs, req)
	f.gotCtxes = append(f.gotCtxes, ctx)
	if f.err != nil {
		return nil, f.err
	}
	id := fleet.AllocationID(f.nextID.Add(1))
	return &fleet.Allocation{ID: id, Address: f.address, Status: fleet.StatusReady}, nil
}

// Deallocate enforces tenant context — the real fleet.Manager.Deallocate
// goes through the store, which filters by tenant; callers that forget to
// pass a tenant-tagged ctx (a real bug we shipped once) must fail here too.
func (f *fakeAllocator) Deallocate(ctx context.Context, id fleet.AllocationID) error {
	if _, err := db.TenantFromContext(ctx); err != nil {
		return fmt.Errorf("fakeAllocator.Deallocate: %w", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deallocated = append(f.deallocated, id)
	return nil
}

// Called returns the number of Allocate invocations. Use this in tests
// that run the worker on a goroutine.
func (f *fakeAllocator) Called() int64 { return f.called.Load() }

// Deallocated returns the AllocationIDs that have been released. Tests
// assert orphan-cleanup paths by checking this.
func (f *fakeAllocator) Deallocated() []fleet.AllocationID {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fleet.AllocationID, len(f.deallocated))
	copy(out, f.deallocated)
	return out
}

type fakeNotifier struct {
	mu            sync.Mutex
	sent          []sentMessage
	failErr       error
	failForUserID int64 // when non-zero, only this player_id gets ErrNotConnected
}

type sentMessage struct {
	tenantID, playerID int64
	msg                realtime.Message
}

func (f *fakeNotifier) Send(_ context.Context, tenantID, playerID int64, msg realtime.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return f.failErr
	}
	if f.failForUserID != 0 && playerID == f.failForUserID {
		return realtime.ErrNotConnected
	}
	f.sent = append(f.sent, sentMessage{tenantID, playerID, msg})
	return nil
}

func (f *fakeNotifier) Sent() []sentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sentMessage, len(f.sent))
	copy(out, f.sent)
	return out
}

func enqueue(t *testing.T, q *matchmaker.MemQueue, req matchmaker.EnqueueRequest) *matchmaker.Ticket {
	t.Helper()
	ticket, err := q.Enqueue(context.Background(), req)
	require.NoError(t, err)
	return ticket
}

// fakeObserver records histogram observations.
type fakeObserver struct{ samples []float64 }

func (o *fakeObserver) Observe(v float64) { o.samples = append(o.samples, v) }

// fakeQueueGauge captures the last pushed queue sample.
type fakeQueueGauge struct{ last []matchmaker.BucketStat }

func (g *fakeQueueGauge) SetQueueStats(stats []matchmaker.BucketStat) { g.last = stats }

func TestWorkerObservesTimeToMatchPerCommittedTicket(t *testing.T) {
	q := matchmaker.NewMemQueue()
	obs := &fakeObserver{}
	w := matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{TimeToMatch: obs})

	// Two match_only tickets that pair into one match.
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 2, PlayerID: 3, Mode: matchmaker.ModeMatchOnly, GameMode: "g", MinCount: 2, MaxCount: 2})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 2, PlayerID: 4, Mode: matchmaker.ModeMatchOnly, GameMode: "g", MinCount: 2, MaxCount: 2})

	require.NoError(t, w.Tick(context.Background()))

	require.Len(t, obs.samples, 2, "one observation per committed ticket")
	for _, s := range obs.samples {
		assert.GreaterOrEqual(t, s, 0.0)
	}
}

func TestWorkerCollectStatsPushesQueueSample(t *testing.T) {
	q := matchmaker.NewMemQueue()
	gauge := &fakeQueueGauge{}
	w := matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{QueueGauge: gauge})

	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 2, PlayerID: 3, Mode: matchmaker.ModeMatchOnly, GameMode: "g"})

	require.NoError(t, w.CollectStats(context.Background()))

	require.Len(t, gauge.last, 1)
	assert.Equal(t, int64(1), gauge.last[0].Depth)
	assert.Equal(t, "match_only", gauge.last[0].Mode)
}

func TestWorkerAllocatesAndNotifiesOnFullBucket(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	hub := &fakeNotifier{}
	w := matchmaker.NewWorker(q, alloc, hub, matchmaker.WorkerConfig{})

	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	require.NoError(t, w.Tick(context.Background()))

	assert.Equal(t, int64(1), alloc.Called())
	sent := hub.Sent()
	require.Len(t, sent, 1)
	assert.Equal(t, int64(1), sent[0].tenantID)
	assert.Equal(t, int64(42), sent[0].playerID)
	assert.Equal(t, "matchmaker_matched", sent[0].msg.Type)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(sent[0].msg.Payload, &payload))
	assert.Equal(t, "10.0.0.1:7777", payload["address"])
}

func TestWorkerLeavesTicketQueuedBelowMinCount(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{})

	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, Region: "us-east-1", GameMode: "1v1", PlayerID: 1, MinCount: 2, MaxCount: 2})

	require.NoError(t, w.Tick(context.Background()))

	assert.Equal(t, int64(0), alloc.Called())
}

func TestWorkerForwardsTenantContextToAllocator(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 99, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	require.NoError(t, w.Tick(context.Background()))

	require.Len(t, alloc.gotCtxes, 1)
	tid, err := db.TenantFromContext(alloc.gotCtxes[0])
	require.NoError(t, err)
	assert.Equal(t, int64(99), tid)
	pid, ok := db.ProjectFromContext(alloc.gotCtxes[0])
	require.True(t, ok)
	assert.Equal(t, int64(7), pid)
}

func TestWorkerFailsTicketAfterMaxAttempts(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{err: errors.New("backend down")}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{MaxAttempts: 1})
	ticket := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), ticket.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusFailed, got.Status)
}

func TestWorkerRetriesUnderAttemptCap(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{err: errors.New("backend down")}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{MaxAttempts: 3})
	ticket := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), ticket.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusQueued, got.Status, "first allocator failure under cap should leave the ticket queued")
}

func TestWorkerDeallocatesOrphanWhenCommitFindsNoRows(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	hub := &fakeNotifier{}
	t1 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	// Race: player cancels mid-allocate. Allocate takes long enough that
	// the cancel runs between ClaimBucket and CommitClaim; CommitClaim then
	// affects 0 rows and the worker should release the orphan allocation.
	go func() {
		time.Sleep(5 * time.Millisecond)
		_ = q.Cancel(db.WithTenant(context.Background(), 1), t1.ID, 42)
	}()
	delayed := &delayingAllocator{inner: alloc, delay: 20 * time.Millisecond}
	w := matchmaker.NewWorker(q, delayed, hub, matchmaker.WorkerConfig{})

	require.NoError(t, w.Tick(context.Background()))

	assert.Equal(t, int64(1), alloc.Called(), "Allocate should have run once")
	require.Eventually(t, func() bool { return len(alloc.Deallocated()) == 1 }, time.Second, 5*time.Millisecond,
		"orphan allocation should have been released")
	assert.Empty(t, hub.Sent(), "no MatchReady should be sent when CommitClaim affects 0 rows")
}

// matchSpy records the match rows a worker creates and deletes, so a test can
// assert that a match whose tickets never committed does not survive.
type matchSpy struct {
	*matchmaker.MemQueue
	mu      sync.Mutex
	created []string
	deleted []string
}

func (s *matchSpy) CreateMatch(ctx context.Context, m *matchmaker.Match) error {
	s.mu.Lock()
	s.created = append(s.created, m.ID)
	s.mu.Unlock()
	return s.MemQueue.CreateMatch(ctx, m)
}

func (s *matchSpy) DeleteUnclaimedMatch(ctx context.Context, id string) error {
	s.mu.Lock()
	s.deleted = append(s.deleted, id)
	s.mu.Unlock()
	return s.MemQueue.DeleteUnclaimedMatch(ctx, id)
}

func (s *matchSpy) snapshot() (created, deleted []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.created...), append([]string(nil), s.deleted...)
}

// The worker inserts the match row before it commits the tickets. When the
// commit affects no rows the server is released, but the row itself still
// counts against the player's live fleet-allocation cap until the match TTL
// elapses, so it has to go too.
func TestWorkerDeletesOrphanMatchWhenCommitFindsNoRows(t *testing.T) {
	spy := &matchSpy{MemQueue: matchmaker.NewMemQueue()}
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	t1 := enqueue(t, spy.MemQueue, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	go func() {
		time.Sleep(5 * time.Millisecond)
		_ = spy.Cancel(db.WithTenant(context.Background(), 1), t1.ID, 42)
	}()
	delayed := &delayingAllocator{inner: alloc, delay: 20 * time.Millisecond}
	w := matchmaker.NewWorker(spy, delayed, &fakeNotifier{}, matchmaker.WorkerConfig{})

	require.NoError(t, w.Tick(context.Background()))
	require.Eventually(t, func() bool { return len(alloc.Deallocated()) == 1 }, time.Second, 5*time.Millisecond,
		"orphan allocation should have been released")

	require.Eventually(t, func() bool {
		_, deleted := spy.snapshot()
		return len(deleted) == 1
	}, time.Second, 5*time.Millisecond, "orphan match row should have been deleted")

	created, deleted := spy.snapshot()
	require.Len(t, created, 1)
	assert.Equal(t, created, deleted, "the deleted match is the one the worker created")

	_, err := spy.GetMatch(db.WithTenant(context.Background(), 1), created[0])
	assert.ErrorIs(t, err, matchmaker.ErrNotFound, "orphan match must not be readable")
}

// delayingAllocator wraps another allocator and sleeps in Allocate so tests
// can race a Cancel against the commit step.
type delayingAllocator struct {
	inner *fakeAllocator
	delay time.Duration
}

func (d *delayingAllocator) Allocate(ctx context.Context, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	time.Sleep(d.delay)
	return d.inner.Allocate(ctx, req)
}

func (d *delayingAllocator) Deallocate(ctx context.Context, id fleet.AllocationID) error {
	return d.inner.Deallocate(ctx, id)
}

func TestWorkerIsolatesTenantsAndProjects(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{})

	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 1, Region: "r", GameMode: "g", MinCount: 2, MaxCount: 2})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 2, Region: "r", GameMode: "g", MinCount: 2, MaxCount: 2})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 2, ProjectID: 7, FleetID: 5, PlayerID: 1, Region: "r", GameMode: "g", MinCount: 2, MaxCount: 2})

	require.NoError(t, w.Tick(context.Background()))

	assert.Equal(t, int64(1), alloc.Called())
	require.Len(t, alloc.gotReqs, 1)
	assert.Equal(t, int64(1), alloc.gotReqs[0].TenantID)
	assert.Equal(t, 2, alloc.gotReqs[0].Capacity)
}

// listenerQueue wraps a MemQueue with an in-memory Listener so the worker
// exercises the LISTEN-driven code path without needing Postgres.
type listenerQueue struct {
	*matchmaker.MemQueue
	events chan matchmaker.Bucket
}

func newListenerQueue() *listenerQueue {
	return &listenerQueue{MemQueue: matchmaker.NewMemQueue(), events: make(chan matchmaker.Bucket, 8)}
}

func (q *listenerQueue) Listen(ctx context.Context, fn func(matchmaker.Bucket)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case b := <-q.events:
			fn(b)
		}
	}
}

func TestWorkerProcessesBucketOnListenerEvent(t *testing.T) {
	q := newListenerQueue()
	alloc := &fakeAllocator{address: "10.0.0.42:7777"}
	hub := &fakeNotifier{}
	w := matchmaker.NewWorker(q, alloc, hub, matchmaker.WorkerConfig{
		Interval: time.Hour,
	})
	enqueue(t, q.MemQueue, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	q.events <- matchmaker.Bucket{TenantID: 1, ProjectID: 7, Mode: matchmaker.ModeFleetAllocation, FleetID: 5, Region: "us-east-1", GameMode: "1v1"}

	require.Eventually(t, func() bool { return alloc.Called() == 1 }, 2*time.Second, 10*time.Millisecond, "worker did not wake on listener event")
	require.Eventually(t, func() bool { return len(hub.Sent()) == 1 }, 2*time.Second, 10*time.Millisecond)
}

// gatedListenerQueue is a listenerQueue whose ClaimBucket blocks until the
// gate closes, and which records how many claims entered per bucket and the
// maximum that ran concurrently. It exercises the consumer pool's per-bucket
// serialization without Postgres.
type gatedListenerQueue struct {
	*matchmaker.MemQueue
	events  chan matchmaker.Bucket
	gate    chan struct{}
	mu      sync.Mutex
	entered map[matchmaker.Bucket]int
	active  map[matchmaker.Bucket]int
	maxSeen map[matchmaker.Bucket]int
}

func newGatedListenerQueue() *gatedListenerQueue {
	return &gatedListenerQueue{
		MemQueue: matchmaker.NewMemQueue(),
		events:   make(chan matchmaker.Bucket, 8),
		gate:     make(chan struct{}),
		entered:  make(map[matchmaker.Bucket]int),
		active:   make(map[matchmaker.Bucket]int),
		maxSeen:  make(map[matchmaker.Bucket]int),
	}
}

func (q *gatedListenerQueue) Listen(ctx context.Context, fn func(matchmaker.Bucket)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case b := <-q.events:
			fn(b)
		}
	}
}

func (q *gatedListenerQueue) ListWaiting(ctx context.Context, b matchmaker.Bucket, max int) ([]*matchmaker.Ticket, error) {
	q.mu.Lock()
	q.entered[b]++
	q.active[b]++
	if q.active[b] > q.maxSeen[b] {
		q.maxSeen[b] = q.active[b]
	}
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.active[b]--
		q.mu.Unlock()
	}()
	select {
	case <-q.gate:
	case <-ctx.Done():
	}
	return q.MemQueue.ListWaiting(ctx, b, max)
}

func (q *gatedListenerQueue) enteredCount(b matchmaker.Bucket) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.entered[b]
}

func (q *gatedListenerQueue) maxConcurrent(b matchmaker.Bucket) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.maxSeen[b]
}

func TestWorkerSerializesSameBucketAcrossConsumerPool(t *testing.T) {
	q := newGatedListenerQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{
		Interval:      time.Hour,
		SweepInterval: time.Hour,
		WorkerCount:   4,
	})
	enqueue(t, q.MemQueue, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 41, Region: "us-east-1", GameMode: "1v1"})
	enqueue(t, q.MemQueue, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "coop"})
	bucketA := matchmaker.Bucket{TenantID: 1, ProjectID: 7, Mode: matchmaker.ModeFleetAllocation, FleetID: 5, Region: "us-east-1", GameMode: "1v1"}
	bucketB := matchmaker.Bucket{TenantID: 1, ProjectID: 7, Mode: matchmaker.ModeFleetAllocation, FleetID: 5, Region: "us-east-1", GameMode: "coop"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	// The startup drain delivers one event per bucket; both block at the
	// closed gate, proving distinct buckets run in parallel.
	require.Eventually(t, func() bool {
		return q.enteredCount(bucketA) == 1 && q.enteredCount(bucketB) == 1
	}, 2*time.Second, 10*time.Millisecond, "one claim per bucket should be in flight")

	// Duplicate same-bucket events must coalesce behind the in-flight run
	// instead of entering a concurrent claim.
	q.events <- bucketA
	q.events <- bucketA
	assert.Never(t, func() bool { return q.enteredCount(bucketA) > 1 },
		300*time.Millisecond, 20*time.Millisecond,
		"duplicate events for an in-flight bucket must not claim concurrently")

	close(q.gate)

	// The coalesced duplicates trigger a rerun once the first pass finishes.
	// Assert >=2 rather than an exact count — a duplicate consumed just as the
	// run finishes legitimately reprocesses — and rely on maxConcurrent for the
	// safety property.
	require.Eventually(t, func() bool { return q.enteredCount(bucketA) >= 2 },
		2*time.Second, 10*time.Millisecond, "queued-behind rerun should re-claim the bucket")
	assert.Equal(t, 1, q.maxConcurrent(bucketA), "same-bucket claims must never overlap")
	assert.Equal(t, 1, q.maxConcurrent(bucketB))
}

func TestWorkerCoalescesSameBucketEventsIntoOneRerun(t *testing.T) {
	q := newGatedListenerQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{
		Interval:      time.Hour,
		SweepInterval: time.Hour,
		WorkerCount:   4,
	})
	enqueue(t, q.MemQueue, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 41, Region: "us-east-1", GameMode: "1v1"})
	bucket := matchmaker.Bucket{TenantID: 1, ProjectID: 7, Mode: matchmaker.ModeFleetAllocation, FleetID: 5, Region: "us-east-1", GameMode: "1v1"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	require.Eventually(t, func() bool { return q.enteredCount(bucket) == 1 },
		2*time.Second, 10*time.Millisecond)

	for range 3 {
		q.events <- bucket
	}
	// While the in-flight run is pinned by the closed gate, all three
	// duplicates must coalesce — none may open a second concurrent claim, so
	// the entered count cannot rise above the one in-flight run. This is the
	// deterministic coalescing guarantee (independent of scheduler timing).
	assert.Never(t, func() bool { return q.enteredCount(bucket) > 1 },
		300*time.Millisecond, 20*time.Millisecond,
		"mid-run duplicates must coalesce, not open concurrent claims")

	close(q.gate)

	// Releasing the gate fires the coalesced rerun; the bucket is reprocessed
	// (>=2) and never ran two claims at once.
	require.Eventually(t, func() bool { return q.enteredCount(bucket) >= 2 },
		2*time.Second, 10*time.Millisecond, "coalesced duplicates trigger a rerun")
	assert.Equal(t, 1, q.maxConcurrent(bucket), "same-bucket claims must never overlap")
}

// When the only matched player is no longer connected, the allocation stays
// alive until the match lease expires so polling can still recover it.
func TestWorkerKeepsAllocationWhenNoClientIsReachableForPolling(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	hub := &fakeNotifier{failErr: realtime.ErrNotConnected}
	w := matchmaker.NewWorker(q, alloc, hub, matchmaker.WorkerConfig{})

	ticket := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "r", GameMode: "g"})

	require.NoError(t, w.Tick(context.Background()))
	assert.Equal(t, int64(1), alloc.Called())
	assert.Empty(t, alloc.Deallocated(), "polling clients retain the allocation until the match lease expires")

	tenantCtx := db.WithTenant(context.Background(), 1)
	got, err := q.Get(tenantCtx, ticket.ID, ticket.PlayerID)
	require.NoError(t, err)
	match, err := q.GetMatch(tenantCtx, got.MatchID)
	require.NoError(t, err)
	assert.Equal(t, fleet.AllocationID(1), match.AllocationID)
	assert.True(t, match.ClaimedAt.IsZero())
}

// Multi-player match where one player is offline but others got the push:
// the allocation must NOT be released — the reachable players will still
// connect to the server and the offline one can reconnect.
func TestWorkerKeepsAllocationWhenAnyClientReachable(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	hub := &fakeNotifier{failForUserID: 42} // one of two players is offline
	w := matchmaker.NewWorker(q, alloc, hub, matchmaker.WorkerConfig{})

	ticket := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 41, Region: "r", GameMode: "g", MinCount: 2, MaxCount: 2})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "r", GameMode: "g", MinCount: 2, MaxCount: 2})

	require.NoError(t, w.Tick(context.Background()))
	assert.Equal(t, int64(1), alloc.Called())
	assert.Empty(t, alloc.Deallocated(),
		"allocation must persist when at least one client received match_ready")
	tenantCtx := db.WithTenant(context.Background(), 1)
	got, err := q.Get(tenantCtx, ticket.ID, ticket.PlayerID)
	require.NoError(t, err)
	match, err := q.GetMatch(tenantCtx, got.MatchID)
	require.NoError(t, err)
	assert.False(t, match.ClaimedAt.IsZero(), "WebSocket delivery claims the allocation lease")
}

func TestWorkerRunWaitsForGoroutinesOnShutdown(t *testing.T) {
	q := newListenerQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{
		Interval:      time.Hour,
		SweepInterval: time.Hour,
		WorkerCount:   2,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Worker.Run did not return after ctx cancel — goroutines leaked")
	}
}

// Another server can have a backend, and this one must not use up the attempts
// of the tickets.
func TestWorkerWithNilAllocatorLeavesFleetTicketsQueued(t *testing.T) {
	q := matchmaker.NewMemQueue()
	w := matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{MaxAttempts: 1})
	ticket := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), ticket.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusQueued, got.Status)
}

func fleetTicket(t *testing.T, q *matchmaker.MemQueue, player int64, region string) *matchmaker.Ticket {
	t.Helper()
	return enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: player, Region: region, GameMode: "1v1"})
}

func ticketStatus(t *testing.T, q *matchmaker.MemQueue, ticket *matchmaker.Ticket, player int64) matchmaker.Status {
	t.Helper()
	got, err := q.Get(db.WithTenant(context.Background(), 1), ticket.ID, player)
	require.NoError(t, err)
	return got.Status
}

func TestWorkerLeavesFleetTicketsQueuedWhenTheFleetIsFull(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{err: fmt.Errorf("allocate: %w", fleet.ErrCapacity)}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{MaxAttempts: 1})
	ticket := fleetTicket(t, q, 42, "us-east-1")

	require.NoError(t, w.Tick(context.Background()))

	assert.Equal(t, matchmaker.StatusQueued, ticketStatus(t, q, ticket, 42))
}

func TestWorkerWaitsAfterAFailedServerStart(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		waitTime time.Duration
		region   string
		want     int64
	}{
		"a full fleet":            {fleet.ErrCapacity, time.Hour, "us-east-1", 1},
		"a full project":          {fleet.ErrLiveAllocationLimit, time.Hour, "us-east-1", 1},
		"a provider error":        {errors.New("backend down"), time.Hour, "us-east-1", 1},
		"control: no wait time":   {errors.New("backend down"), 0, "us-east-1", 4},
		"control: another region": {errors.New("backend down"), time.Hour, "eu-west-1", 2},
	} {
		t.Run(name, func(t *testing.T) {
			q := matchmaker.NewMemQueue()
			alloc := &fakeAllocator{err: tc.err}
			w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{MaxAttempts: 10, FleetRetryAfter: tc.waitTime})
			fleetTicket(t, q, 42, "us-east-1")
			fleetTicket(t, q, 43, tc.region)

			require.NoError(t, w.Tick(context.Background()))
			require.NoError(t, w.Tick(context.Background()))

			assert.Equal(t, tc.want, alloc.Called())
		})
	}
}

// A busy or changed connection waits like a full fleet and costs no attempt;
// the other errors of a start on a connection cost one.
func TestWorker_should_handle_each_connection_error_of_a_start(t *testing.T) {
	tests := map[string]struct {
		err  error
		want matchmaker.Status
	}{
		"busy connection":        {fleet.ErrConnectionBusy, matchmaker.StatusQueued},
		"changed connection":     {fleet.ErrConnectionChanged, matchmaker.StatusQueued},
		"deleted connection":     {fleet.ErrConnectionGone, matchmaker.StatusFailed},
		"grant off":              {fleet.ErrFeatureRevoked, matchmaker.StatusFailed},
		"no platform default":    {fleet.ErrNoPlatformDefault, matchmaker.StatusFailed},
		"plugin too old":         {fleet.ErrPluginTooOld, matchmaker.StatusFailed},
		"plugin not allowed":     {fleet.ErrPluginNotAllowed, matchmaker.StatusFailed},
		"class of a plugin call": {fleet.ErrConnectionUnreachable, matchmaker.StatusFailed},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			q := matchmaker.NewMemQueue()
			alloc := &fakeAllocator{err: fmt.Errorf("allocate: %w", tt.err)}
			w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{MaxAttempts: 1})
			ticket := fleetTicket(t, q, 42, "us-east-1")

			require.NoError(t, w.Tick(context.Background()))

			assert.Equal(t, tt.want, ticketStatus(t, q, ticket, 42))
		})
	}
}

func TestWorkerStartsAServerAgainAfterTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := matchmaker.NewMemQueue()
		alloc := &fakeAllocator{err: fleet.ErrCapacity, address: "10.0.0.1:7777"}
		w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{FleetRetryAfter: 10 * time.Second})
		ticket := fleetTicket(t, q, 42, "us-east-1")
		require.NoError(t, w.Tick(t.Context()))
		alloc.err = nil

		time.Sleep(10 * time.Second)
		require.NoError(t, w.Tick(t.Context()))

		assert.Equal(t, matchmaker.StatusMatched, ticketStatus(t, q, ticket, 42))
	})
}

// The groups behind the first one did not try, so they lose no attempt.
func TestWorkerFailsOnlyTheGroupThatTriedTheServerStart(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{err: errors.New("backend down")}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{MaxAttempts: 1, FleetRetryAfter: time.Hour})
	first, second := fleetTicket(t, q, 42, "us-east-1"), fleetTicket(t, q, 43, "us-east-1")

	require.NoError(t, w.Tick(context.Background()))

	assert.Equal(t, []matchmaker.Status{matchmaker.StatusFailed, matchmaker.StatusQueued},
		[]matchmaker.Status{ticketStatus(t, q, first, 42), ticketStatus(t, q, second, 43)})
}

func TestWorkerMatchesMatchOnlyTicketsWithSharedMatchID(t *testing.T) {
	q := matchmaker.NewMemQueue()
	hub := &fakeNotifier{}
	w := matchmaker.NewWorker(q, nil, hub, matchmaker.WorkerConfig{})

	t1 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 41, Mode: matchmaker.ModeMatchOnly, Region: "eu-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})
	t2 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeMatchOnly, Region: "eu-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})

	require.NoError(t, w.Tick(context.Background()))

	tctx := db.WithTenant(context.Background(), 1)
	g1, err := q.Get(tctx, t1.ID, 41)
	require.NoError(t, err)
	g2, err := q.Get(tctx, t2.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusMatched, g1.Status)
	assert.Equal(t, matchmaker.StatusMatched, g2.Status)
	assert.NotEmpty(t, g1.MatchID)
	assert.Equal(t, g1.MatchID, g2.MatchID, "both tickets share one match id")
	assert.Empty(t, g1.MatchAddress, "match_only has no server address")

	match, err := q.GetMatch(tctx, g1.MatchID)
	require.NoError(t, err)
	require.Len(t, match.Roster, 2, "match record carries the full roster for poll recovery")
}

func TestWorkerCommitsMatchOnlyEvenWhenNobodyConnected(t *testing.T) {
	q := matchmaker.NewMemQueue()
	hub := &fakeNotifier{failErr: realtime.ErrNotConnected}
	w := matchmaker.NewWorker(q, nil, hub, matchmaker.WorkerConfig{})

	ticket := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeMatchOnly})

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), ticket.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusMatched, got.Status,
		"match_only has no resource to reclaim — the match stands and is recoverable by polling")
	assert.NotEmpty(t, got.MatchID)
}

// countingCounter is a test double for the worker's Counter metric hook.
type countingCounter struct{ n atomic.Int64 }

func (c *countingCounter) Inc() { c.n.Add(1) }

// cancelDuringCommitQueue cancels one ticket the first time CommitTickets is
// invoked, simulating a member who bails between claim and commit so the
// commit comes up short. Everything else delegates to the embedded MemQueue.
type cancelDuringCommitQueue struct {
	*matchmaker.MemQueue
	tenantID     int64
	cancelID     int64
	cancelPlayer int64
	once         sync.Once
}

func (q *cancelDuringCommitQueue) CommitTickets(ctx context.Context, claim *matchmaker.Claim, ids []int64, matchID, addr, proto string) (int64, error) {
	q.once.Do(func() {
		_ = q.Cancel(db.WithTenant(context.Background(), q.tenantID), q.cancelID, q.cancelPlayer)
	})
	return q.MemQueue.CommitTickets(ctx, claim, ids, matchID, addr, proto)
}

func TestWorkerShortCommitReturnsSurvivorsAndSuppressesEvent(t *testing.T) {
	mq := matchmaker.NewMemQueue()
	players := []int64{41, 42, 43, 44}
	ids := make([]int64, 0, len(players))
	for _, p := range players {
		tk := enqueue(t, mq, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: p, Mode: matchmaker.ModeMatchOnly, Region: "eu-1", GameMode: "1v1", MinCount: 2, MaxCount: 4})
		ids = append(ids, tk.ID)
	}
	// Player 44 cancels between claim and commit → 3 survivors.
	q := &cancelDuringCommitQueue{MemQueue: mq, tenantID: 1, cancelID: ids[3], cancelPlayer: 44}
	hub := &fakeNotifier{}
	shortCommits := &countingCounter{}
	w := matchmaker.NewWorker(q, nil, hub, matchmaker.WorkerConfig{ShortCommitCounter: shortCommits})

	require.NoError(t, w.Tick(context.Background()))

	assert.Empty(t, hub.Sent(), "a short commit delivers no matched event")
	assert.Equal(t, int64(1), shortCommits.n.Load(), "short commit is metered")
	tctx := db.WithTenant(context.Background(), 1)
	cancelled, err := q.Get(tctx, ids[3], 44)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusCancelled, cancelled.Status)
	for i := 0; i < 3; i++ {
		s, err := q.Get(tctx, ids[i], players[i])
		require.NoError(t, err)
		assert.Equal(t, matchmaker.StatusQueued, s.Status, "survivors return to the queue penalty-free")
	}

	// The survivors rematch on the next pass with the canceller absent.
	require.NoError(t, w.Tick(context.Background()))
	sent := hub.Sent()
	require.Len(t, sent, 3, "three survivors matched")
	var payload struct {
		Users []struct {
			PlayerID int64 `json:"player_id"`
		} `json:"users"`
	}
	require.NoError(t, json.Unmarshal(sent[0].msg.Payload, &payload))
	require.Len(t, payload.Users, 3)
	for _, u := range payload.Users {
		assert.NotEqual(t, int64(44), u.PlayerID, "a cancelled player never appears in a delivered roster")
	}
}

func TestWorkerShortCommitDeallocatesFleetAllocation(t *testing.T) {
	mq := matchmaker.NewMemQueue()
	players := []int64{51, 52}
	ids := make([]int64, 0, len(players))
	for _, p := range players {
		tk := enqueue(t, mq, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: p, Mode: matchmaker.ModeFleetAllocation, Region: "us-east-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})
		ids = append(ids, tk.ID)
	}
	q := &cancelDuringCommitQueue{MemQueue: mq, tenantID: 1, cancelID: ids[1], cancelPlayer: 52}
	alloc := &fakeAllocator{address: "10.0.0.9:7777"}
	hub := &fakeNotifier{}
	w := matchmaker.NewWorker(q, alloc, hub, matchmaker.WorkerConfig{})

	require.NoError(t, w.Tick(context.Background()))

	assert.Empty(t, hub.Sent(), "no event on a short commit")
	assert.Equal(t, int64(1), alloc.Called())
	require.Len(t, alloc.Deallocated(), 1, "the orphan allocation is reclaimed on a short commit")
}

// lostCommitResponseQueue commits the tickets and then returns an error, as a
// commit whose response does not arrive.
type lostCommitResponseQueue struct {
	*matchmaker.MemQueue
}

func (q *lostCommitResponseQueue) CommitTickets(ctx context.Context, claim *matchmaker.Claim, ids []int64, matchID, addr, proto string) (int64, error) {
	if _, err := q.MemQueue.CommitTickets(ctx, claim, ids, matchID, addr, proto); err != nil {
		return 0, err
	}
	return 0, errors.New("response lost after commit")
}

// A counterexample from the Quint model in specs/quint/matchmaker.qnt.
func TestWorkerKeepsFleetAllocationWhenCommitResponseIsLost(t *testing.T) {
	mq := matchmaker.NewMemQueue()
	first := enqueue(t, mq, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 61, Mode: matchmaker.ModeFleetAllocation, Region: "us-east-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})
	enqueue(t, mq, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 62, Mode: matchmaker.ModeFleetAllocation, Region: "us-east-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})
	alloc := &fakeAllocator{address: "10.0.0.9:7777"}
	w := matchmaker.NewWorker(&lostCommitResponseQueue{MemQueue: mq}, alloc, &fakeNotifier{}, matchmaker.WorkerConfig{})

	require.NoError(t, w.Tick(context.Background()))

	ticket, err := mq.Get(db.WithTenant(context.Background(), 1), first.ID, 61)
	require.NoError(t, err)
	require.Equal(t, matchmaker.StatusMatched, ticket.Status)
	assert.Empty(t, alloc.Deallocated(), "the matched tickets point to this server")
}

type fakeSessionCreator struct {
	mu      sync.Mutex
	calls   []fakeSessionCall
	err     error
	nextSeq int
}

type fakeSessionCall struct {
	projectID int64
	gameMode  string
	players   []int64
}

func (f *fakeSessionCreator) CreateMatchSession(_ context.Context, projectID int64, gameMode string, players []int64) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", "", f.err
	}
	f.calls = append(f.calls, fakeSessionCall{projectID, gameMode, players})
	f.nextSeq++
	return fmt.Sprintf("gs_%d", f.nextSeq), fmt.Sprintf("CODE%02d", f.nextSeq), nil
}

func TestWorkerGameSessionModeCreatesSessionForRoster(t *testing.T) {
	q := matchmaker.NewMemQueue()
	hub := &fakeNotifier{}
	sessions := &fakeSessionCreator{}
	w := matchmaker.NewWorker(q, nil, hub, matchmaker.WorkerConfig{Sessions: sessions})

	t1 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 41, Mode: matchmaker.ModeGameSession, GameMode: "coop", MinCount: 2, MaxCount: 2})
	t2 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeGameSession, GameMode: "coop", MinCount: 2, MaxCount: 2})

	require.NoError(t, w.Tick(context.Background()))

	require.Len(t, sessions.calls, 1)
	assert.Equal(t, int64(7), sessions.calls[0].projectID)
	assert.Equal(t, "coop", sessions.calls[0].gameMode)
	assert.ElementsMatch(t, []int64{41, 42}, sessions.calls[0].players)

	tctx := db.WithTenant(context.Background(), 1)
	g1, err := q.Get(tctx, t1.ID, 41)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusMatched, g1.Status)

	match, err := q.GetMatch(tctx, g1.MatchID)
	require.NoError(t, err)
	assert.Equal(t, "gs_1", match.SessionID)
	assert.Equal(t, "CODE01", match.JoinCode)

	sent := hub.Sent()
	require.Len(t, sent, 2)
	var payload struct {
		SessionID string `json:"session_id"`
		JoinCode  string `json:"join_code"`
	}
	require.NoError(t, json.Unmarshal(sent[0].msg.Payload, &payload))
	assert.Equal(t, "gs_1", payload.SessionID)
	assert.Equal(t, "CODE01", payload.JoinCode)
	_ = t2
}

func TestWorkerGameSessionModeFailsTicketsWhenSessionCreationFails(t *testing.T) {
	q := matchmaker.NewMemQueue()
	sessions := &fakeSessionCreator{err: errors.New("db down")}
	w := matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{MaxAttempts: 1, Sessions: sessions})

	ticket := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeGameSession})

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), ticket.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusFailed, got.Status,
		"session-creation failure follows the allocation-failure path")
}

func TestWorkerGameSessionModeLeavesTicketsQueuedOnCapacityError(t *testing.T) {
	q := matchmaker.NewMemQueue()
	sessions := &fakeSessionCreator{err: fmt.Errorf("create session: %w", matchmaker.ErrCapacity)}
	w := matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{MaxAttempts: 1, Sessions: sessions})

	ticket := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeGameSession})

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), ticket.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusQueued, got.Status,
		"a capacity error must not consume the attempt budget")
}

func TestWorkerCountsCapacityReturns(t *testing.T) {
	q := matchmaker.NewMemQueue()
	sessions := &fakeSessionCreator{err: fmt.Errorf("create session: %w", matchmaker.ErrCapacity)}
	counter := &countingCounter{}
	w := matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{
		MaxAttempts: 1, Sessions: sessions, CapacityReturnCounter: counter})

	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeGameSession})

	require.NoError(t, w.Tick(context.Background()))

	assert.Equal(t, int64(1), counter.n.Load())
}

func TestWorkerMatchOnlyDesignatesHostAndSurfacesPeerAttributes(t *testing.T) {
	q := matchmaker.NewMemQueue()
	hub := &fakeNotifier{}
	w := matchmaker.NewWorker(q, nil, hub, matchmaker.WorkerConfig{})

	// Player 41 queues first → oldest ticket → host.
	t1 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 41, Mode: matchmaker.ModeMatchOnly, Region: "eu-1", GameMode: "1v1", MinCount: 2, MaxCount: 2, Attributes: json.RawMessage(`{"lobby":"A"}`)})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeMatchOnly, Region: "eu-1", GameMode: "1v1", MinCount: 2, MaxCount: 2, Attributes: json.RawMessage(`{"lobby":"B"}`)})

	require.NoError(t, w.Tick(context.Background()))

	tctx := db.WithTenant(context.Background(), 1)
	g1, err := q.Get(tctx, t1.ID, 41)
	require.NoError(t, err)
	match, err := q.GetMatch(tctx, g1.MatchID)
	require.NoError(t, err)
	assert.Equal(t, int64(41), match.HostPlayerID, "the oldest ticket's player hosts")

	// The roster carries each peer's opaque attributes so match_only P2P can
	// exchange connect info with no extra infrastructure.
	attrs := map[int64]string{}
	for _, r := range match.Roster {
		attrs[r.PlayerID] = string(r.Attributes)
	}
	assert.JSONEq(t, `{"lobby":"A"}`, attrs[41])
	assert.JSONEq(t, `{"lobby":"B"}`, attrs[42])

	sent := hub.Sent()
	require.Len(t, sent, 2)
	var payload struct {
		HostPlayerID int64 `json:"host_player_id"`
		Users        []struct {
			PlayerID   int64           `json:"player_id"`
			Attributes json.RawMessage `json:"attributes"`
		} `json:"users"`
	}
	require.NoError(t, json.Unmarshal(sent[0].msg.Payload, &payload))
	assert.Equal(t, int64(41), payload.HostPlayerID, "matched event names the host")
	require.Len(t, payload.Users, 2)
}

func TestWorkerFleetMatchHasNoHostPlayer(t *testing.T) {
	q := matchmaker.NewMemQueue()
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	hub := &fakeNotifier{}
	w := matchmaker.NewWorker(q, alloc, hub, matchmaker.WorkerConfig{})

	t1 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 41, Mode: matchmaker.ModeFleetAllocation, Region: "us-east-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Mode: matchmaker.ModeFleetAllocation, Region: "us-east-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})

	require.NoError(t, w.Tick(context.Background()))

	tctx := db.WithTenant(context.Background(), 1)
	g1, err := q.Get(tctx, t1.ID, 41)
	require.NoError(t, err)
	match, err := q.GetMatch(tctx, g1.MatchID)
	require.NoError(t, err)
	assert.Zero(t, match.HostPlayerID, "fleet allocations have a server, not a host player")

	var payload map[string]any
	require.NoError(t, json.Unmarshal(hub.Sent()[0].msg.Payload, &payload))
	_, hasHost := payload["host_player_id"]
	assert.False(t, hasHost, "host_player_id omitted for fleet matches")
}

func TestWorkerGameSessionHostMatchesSessionHead(t *testing.T) {
	q := matchmaker.NewMemQueue()
	sessions := &fakeSessionCreator{}
	w := matchmaker.NewWorker(q, nil, &fakeNotifier{}, matchmaker.WorkerConfig{Sessions: sessions})

	t1 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 41, Mode: matchmaker.ModeGameSession, GameMode: "coop", MinCount: 2, MaxCount: 2})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeGameSession, GameMode: "coop", MinCount: 2, MaxCount: 2})

	require.NoError(t, w.Tick(context.Background()))

	require.Len(t, sessions.calls, 1)
	tctx := db.WithTenant(context.Background(), 1)
	g1, err := q.Get(tctx, t1.ID, 41)
	require.NoError(t, err)
	match, err := q.GetMatch(tctx, g1.MatchID)
	require.NoError(t, err)
	// The head of the players slice handed to the session (which becomes the
	// session's HostPlayerID) is the same player the match names as host.
	assert.Equal(t, int64(41), match.HostPlayerID)
	assert.Equal(t, match.HostPlayerID, sessions.calls[0].players[0])
}

func TestWorkerWidensRegionsAfterWindow(t *testing.T) {
	q := matchmaker.NewMemQueue()
	hub := &fakeNotifier{}
	w := matchmaker.NewWorker(q, nil, hub, matchmaker.WorkerConfig{RegionRelaxAfter: time.Nanosecond})

	t1 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 41, Mode: matchmaker.ModeMatchOnly, Region: "eu-1", GameMode: "1v1", MinCount: 2, MaxCount: 2, AllowCrossRegion: true})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeMatchOnly, Region: "us-east-1", GameMode: "1v1", MinCount: 2, MaxCount: 2, AllowCrossRegion: true})
	time.Sleep(time.Millisecond)

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), t1.ID, 41)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusMatched, got.Status,
		"cross-region tickets group once the widen window elapses")
}

func TestWorkerNeverWidensPinnedTickets(t *testing.T) {
	q := matchmaker.NewMemQueue()
	w := matchmaker.NewWorker(q, nil, nil, matchmaker.WorkerConfig{RegionRelaxAfter: time.Nanosecond})

	t1 := enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 41, Mode: matchmaker.ModeMatchOnly, Region: "eu-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})
	enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, PlayerID: 42, Mode: matchmaker.ModeMatchOnly, Region: "us-east-1", GameMode: "1v1", MinCount: 2, MaxCount: 2})
	time.Sleep(time.Millisecond)

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), t1.ID, 41)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusQueued, got.Status,
		"allow_cross_region=false tickets stay pinned to their region")
}

// failCommitQueue wraps MemQueue to force CommitTickets errors, simulating a
// recurring commit failure (transient DB error or a claim/commit bug).
type failCommitQueue struct {
	*matchmaker.MemQueue
	failsLeft int
}

func (q *failCommitQueue) CommitTickets(ctx context.Context, claim *matchmaker.Claim, ids []int64, matchID, addr, proto string) (int64, error) {
	if q.failsLeft > 0 {
		q.failsLeft--
		return 0, errors.New("commit boom")
	}
	return q.MemQueue.CommitTickets(ctx, claim, ids, matchID, addr, proto)
}

// A fleet commit error must release the group through the attempt counter and
// reclaim the allocation, not un-claim the tickets penalty-free — otherwise a
// recurring commit error re-allocates and re-fails forever, churning servers.
func TestWorkerFailsFleetTicketWhenCommitErrorsPastCap(t *testing.T) {
	q := &failCommitQueue{MemQueue: matchmaker.NewMemQueue(), failsLeft: 1}
	alloc := &fakeAllocator{address: "10.0.0.1:7777"}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{MaxAttempts: 1})
	ticket := enqueue(t, q.MemQueue, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: 42, Region: "us-east-1", GameMode: "1v1"})

	require.NoError(t, w.Tick(context.Background()))

	got, err := q.Get(db.WithTenant(context.Background(), 1), ticket.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, matchmaker.StatusFailed, got.Status,
		"commit error should bump attempts to the cap, not un-claim penalty-free")
	assert.Len(t, alloc.Deallocated(), 1, "the orphaned allocation should be reclaimed on commit error")
}

type claimFailsOnce struct {
	*matchmaker.MemQueue
	calls int
	id    string
}

func (q *claimFailsOnce) ClaimMatch(ctx context.Context, id string) (*matchmaker.Match, error) {
	q.calls++
	q.id = id
	if q.calls == 1 {
		return nil, errors.New("connection reset")
	}
	return q.MemQueue.ClaimMatch(ctx, id)
}

func TestWorker_should_claim_a_delivered_match_after_a_database_error(t *testing.T) {
	q := &claimFailsOnce{MemQueue: matchmaker.NewMemQueue()}
	for p := int64(1); p <= 2; p++ {
		enqueue(t, q.MemQueue, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 7, FleetID: 5, PlayerID: p, Mode: matchmaker.ModeFleetAllocation, Region: "eu", GameMode: "g", MinCount: 2, MaxCount: 2})
	}
	hub := &fakeNotifier{}
	w := matchmaker.NewWorker(q, &fakeAllocator{address: "10.0.0.9:7777"}, hub, matchmaker.WorkerConfig{})
	require.NoError(t, w.Tick(t.Context()))
	require.Len(t, hub.Sent(), 2, "both players have the address")

	m, err := q.GetMatch(db.WithTenant(t.Context(), 1), q.id)

	require.NoError(t, err)
	assert.False(t, m.ClaimedAt.IsZero(), "the cleanup job stops this server after 5 minutes")
}
