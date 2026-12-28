package matchmaker_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/matchmaker"
)

type scriptedAllocator struct {
	fakeAllocator
	fn func(ctx context.Context) (*fleet.Allocation, error)
}

func (a *scriptedAllocator) Allocate(ctx context.Context, _ fleet.AllocationRequest) (*fleet.Allocation, error) {
	return a.fn(ctx)
}

type matchCount struct{ n atomic.Int64 }

func (c *matchCount) Inc() { c.n.Add(1) }

func fleetRequest(projectID, playerID int64) matchmaker.EnqueueRequest {
	return matchmaker.EnqueueRequest{TenantID: 1, ProjectID: projectID, FleetID: 1, PlayerID: playerID, Region: "eu", GameMode: "g",
		Mode: matchmaker.ModeFleetAllocation, MinCount: 1, MaxCount: 1}
}

func runWorker(t *testing.T, w *matchmaker.Worker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func TestWorker_should_match_without_a_server_while_all_server_starts_hang(t *testing.T) {
	const workers = 4
	q := matchmaker.NewMemQueue()
	started := make(chan struct{}, 2*workers)
	alloc := &scriptedAllocator{fn: func(ctx context.Context) (*fleet.Allocation, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	for i := range int64(workers) {
		req := fleetRequest(10+i, 100+i)
		req.TenantID = 10 + i // One tenant cannot hold every worker.
		enqueue(t, q, req)
	}
	matches := &matchCount{}
	runWorker(t, matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{
		WorkerCount: workers, Interval: 20 * time.Millisecond, MatchCounter: matches}))
	for range workers {
		<-started
	}

	for _, player := range []int64{201, 202} {
		enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 2, ProjectID: 20, PlayerID: player, GameMode: "g",
			Mode: matchmaker.ModeMatchOnly, MinCount: 2, MaxCount: 2})
	}

	assert.Eventually(t, func() bool { return matches.n.Load() == 1 }, 3*time.Second, 10*time.Millisecond)
}

func TestWorker_should_end_a_server_start_before_the_claim_ends(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  matchmaker.WorkerConfig
		want time.Duration
	}{
		"default": {matchmaker.WorkerConfig{ClaimTTL: 40 * time.Second}, 30 * time.Second},
		"setting": {matchmaker.WorkerConfig{ClaimTTL: 40 * time.Second, AllocateTimeout: 10 * time.Second}, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			q := matchmaker.NewMemQueue()
			enqueue(t, q, fleetRequest(2, 3))
			var left time.Duration
			alloc := &scriptedAllocator{fn: func(ctx context.Context) (*fleet.Allocation, error) {
				deadline, _ := ctx.Deadline()
				left = time.Until(deadline)
				return nil, errors.New("stop")
			}}

			require.NoError(t, matchmaker.NewWorker(q, alloc, nil, tc.cfg).Tick(context.Background()))

			assert.InDelta(t, tc.want.Seconds(), left.Seconds(), 1)
		})
	}
}

func TestWorker_should_go_on_after_a_panic(t *testing.T) {
	q := matchmaker.NewMemQueue()
	enqueue(t, q, fleetRequest(2, 3))
	var calls atomic.Int64
	alloc := &scriptedAllocator{fn: func(context.Context) (*fleet.Allocation, error) {
		if calls.Add(1) == 1 {
			panic("empty answer")
		}
		return &fleet.Allocation{BackendRef: "r", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
	}}
	matches := &matchCount{}

	runWorker(t, matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{
		Interval: 20 * time.Millisecond, ClaimTTL: 50 * time.Millisecond, SweepInterval: 20 * time.Millisecond, MatchCounter: matches}))

	assert.Eventually(t, func() bool { return matches.n.Load() == 1 }, 3*time.Second, 10*time.Millisecond)
}

// The claim lasts 400 ms and a start takes 250 ms, so the second start would
// end after the claim.
func TestWorker_should_not_start_a_server_that_its_claim_cannot_cover(t *testing.T) {
	const claimTTL = 400 * time.Millisecond
	q := &claimClock{MemQueue: matchmaker.NewMemQueue()}
	var late atomic.Int64
	alloc := &scriptedAllocator{fn: func(context.Context) (*fleet.Allocation, error) {
		time.Sleep(250 * time.Millisecond)
		if time.Since(time.Unix(0, q.claimed.Load())) > claimTTL {
			late.Add(1)
		}
		return &fleet.Allocation{BackendRef: "r", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
	}}
	for player := range int64(3) {
		enqueue(t, q.MemQueue, fleetRequest(10, 100+player))
	}
	matches := &matchCount{}
	w := matchmaker.NewWorker(q, alloc, nil, matchmaker.WorkerConfig{ClaimTTL: claimTTL, AllocateTimeout: 300 * time.Millisecond, MatchCounter: matches})

	require.NoError(t, w.Tick(t.Context()))

	assert.Equal(t, []int64{3, 0}, []int64{matches.n.Load(), late.Load()})
}

// claimClock has the time of the last claim.
type claimClock struct {
	*matchmaker.MemQueue
	claimed atomic.Int64
}

func (q *claimClock) ClaimBucket(ctx context.Context, b matchmaker.Bucket, limit int, ttl time.Duration, only ...int64) (*matchmaker.Claim, error) {
	q.claimed.Store(time.Now().UnixNano())
	return q.MemQueue.ClaimBucket(ctx, b, limit, ttl, only...)
}
