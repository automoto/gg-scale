package matchmaker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/matchmaker/query"
	"github.com/automoto/gg-scale/internal/realtime"
	"github.com/automoto/gg-scale/internal/webutil"
)

// Allocator is the slice of fleet.Manager the worker uses. The narrow
// interface keeps the worker test-injectable without dragging the whole
// Manager into unit tests. Deallocate is invoked to clean up the orphan
// when CommitClaim loses a race to Cancel or the sweeper.
type Allocator interface {
	Allocate(ctx context.Context, req fleet.AllocationRequest) (*fleet.Allocation, error)
	Deallocate(ctx context.Context, id fleet.AllocationID) error
}

// Notifier pushes matched envelopes back to matched players. *realtime.Hub
// is the production implementation.
type Notifier interface {
	Send(ctx context.Context, tenantID, playerID int64, msg realtime.Message) error
}

// SessionCreator mints a game session for a matched roster. The narrow
// interface keeps the worker test-injectable without importing the
// gamesession package; gamesession.MatchAdapter is the production
// implementation.
type SessionCreator interface {
	CreateMatchSession(ctx context.Context, projectID int64, gameMode string, players []int64) (sessionID, joinCode string, err error)
}

// Counter is the minimal Prometheus-ish interface the worker uses for the
// dropped-bucket-event metric. Avoids a hard dependency on
// prometheus/client_golang from this package; nil is valid.
type Counter interface {
	Inc()
}

// Observer is the minimal Prometheus-ish interface for a single-sample
// observation (the queued→matched latency histogram). prometheus.Histogram
// satisfies it; nil is valid.
type Observer interface {
	Observe(float64)
}

// QueueGaugeSink receives the sampled per-bucket queue stats each collection
// pass. The metrics layer implements it (resets stale label series, then sets
// the depth + oldest-age gauges). nil — or a Queue without StatsLister —
// disables the sampler.
type QueueGaugeSink interface {
	SetQueueStats(stats []BucketStat)
}

// WorkerConfig controls group formation, scan cadence, and the claim
// lifecycle.
type WorkerConfig struct {
	// RelaxAfter is how long the oldest member of a below-max group waits
	// before the group commits at a smaller (still valid) size. 0 commits
	// undersized groups immediately.
	RelaxAfter time.Duration
	// RegionRelaxAfter is how long a bucket's oldest widen-eligible ticket
	// waits before cross-region grouping unlocks for allow_cross_region
	// tickets. 0 disables cross-region widening.
	RegionRelaxAfter time.Duration
	// Interval is the fallback scan cadence. Defaults to 5s. The worker
	// normally wakes event-driven via Queue's Listener; the ticker catches
	// anything missed during a listener reconnect or when the Queue doesn't
	// implement Listener at all.
	Interval time.Duration
	// WorkerCount is the size of each of the two bucket-processing pools:
	// one for buckets that start a server, one for the others. A backend that
	// hangs can fill only the first. Defaults to 4.
	WorkerCount int
	// ClaimTTL is how long a worker's claim stays valid before the sweeper
	// reclaims it. Defaults to 60s. Must be > the expected Allocate
	// latency by a safe margin.
	ClaimTTL time.Duration
	// AllocateTimeout ends a server start that hangs. It must be below
	// ClaimTTL. Defaults to three quarters of ClaimTTL.
	AllocateTimeout time.Duration
	// MaxAttempts is how many allocate-failed releases a ticket survives
	// before flipping to 'failed'. Defaults to 3.
	MaxAttempts int
	// FleetRetryAfter is how long the worker waits after a server start of a
	// fleet failed, or found the fleet full, before it tries that fleet and
	// region again. 0 means no wait.
	FleetRetryAfter time.Duration
	// SweepInterval is how often the cleanup goroutine sweeps stale
	// claims. Defaults to 60s. Only consulted when the Queue implements
	// Sweeper.
	SweepInterval time.Duration
	// EventDropCounter is incremented when a bucket event is dropped
	// because the consumer pool is saturated. Optional; nil disables.
	EventDropCounter Counter
	// MatchCounter is incremented once per committed match. Optional; nil
	// disables. Lets main wire a Prometheus counter without this package
	// importing the metrics layer.
	MatchCounter Counter
	// ShortCommitCounter is incremented once per short commit (a member
	// drifted between claim and commit, so the group was rolled back and the
	// survivors returned). Optional; nil disables.
	ShortCommitCounter Counter
	// CapacityReturnCounter is incremented once per group returned to the
	// queue because the backend reported ErrCapacity. Optional; nil disables.
	CapacityReturnCounter Counter
	// MatchTTL is the retention window for committed matchmaker_matches
	// rows (the poll-recovery record). Defaults to 24h.
	MatchTTL time.Duration
	// Sessions resolves game_session-mode buckets. nil fails those tickets
	// through the attempt counter.
	Sessions SessionCreator
	// QueryRejectCounter is incremented once per candidate pairing
	// rejected by mutual query acceptance. Optional; nil disables.
	QueryRejectCounter Counter
	// TimeToMatch observes queued→matched latency (seconds) once per
	// committed ticket. Optional; nil disables.
	TimeToMatch Observer
	// QueueGauge receives sampled queue depth + oldest-ticket age every
	// SweepInterval. Optional; nil — or a Queue that isn't a StatsLister —
	// disables the sampler.
	QueueGauge QueueGaugeSink
	Logger     *slog.Logger
}

// Worker consumes the queue, allocates servers, and notifies matched players.
type Worker struct {
	queue Queue
	alloc Allocator
	hub   Notifier
	cfg   WorkerConfig
	log   *slog.Logger

	// mu guards inflight: the per-bucket serialization state for the
	// consumer pool. A bucket key is present while a consumer processes it;
	// true means at least one same-bucket event arrived mid-run and exactly
	// one rerun is queued behind.
	mu       sync.Mutex
	inflight map[Bucket]bool
	// shares holds the tenants that use a consumer now. mu guards it too.
	shares map[tenantPool]*tenantShare
	// fleetWaits has the time of the next try for each fleet that could not
	// start a server. mu guards it too.
	fleetWaits map[fleetRegion]time.Time

	// notifies counts the match events that are being sent.
	notifies sync.WaitGroup
}

// NewWorker constructs a Worker. The queue is required; alloc may be nil
// when no fleet backend is configured (fleet buckets then stay in the queue,
// because another server can have one); notifier may be nil to suppress WS
// pushes (useful in tests).
func NewWorker(q Queue, alloc Allocator, hub Notifier, cfg WorkerConfig) *Worker {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.WorkerCount <= 0 {
		cfg.WorkerCount = 4
	}
	if cfg.ClaimTTL <= 0 {
		cfg.ClaimTTL = 60 * time.Second
	}
	if cfg.AllocateTimeout <= 0 {
		cfg.AllocateTimeout = cfg.ClaimTTL * 3 / 4
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = 60 * time.Second
	}
	if cfg.MatchTTL <= 0 {
		cfg.MatchTTL = 24 * time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Worker{queue: q, alloc: alloc, hub: hub, cfg: cfg, log: cfg.Logger,
		inflight: make(map[Bucket]bool), shares: make(map[tenantPool]*tenantShare),
		fleetWaits: make(map[fleetRegion]time.Time)}
}

// fleetRegion is what a backend selects a server by.
type fleetRegion struct {
	fleetID int64
	region  string
}

// waitForFleet stops server starts for the fleet of b until FleetRetryAfter has
// gone by.
func (w *Worker) waitForFleet(b Bucket) {
	if w.cfg.FleetRetryAfter <= 0 {
		return
	}
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	maps.DeleteFunc(w.fleetWaits, func(_ fleetRegion, until time.Time) bool { return !now.Before(until) })
	w.fleetWaits[fleetRegion{b.FleetID, b.Region}] = now.Add(w.cfg.FleetRetryAfter)
}

func (w *Worker) fleetMustWait(b Bucket) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Now().Before(w.fleetWaits[fleetRegion{b.FleetID, b.Region}])
}

// tenantPool is one tenant in one of the two consumer pools.
type tenantPool struct {
	tenantID int64
	servers  bool
}

// tenantShare counts the consumers of a tenant. waiting has its buckets that
// got none, because one tenant must not hold every consumer.
type tenantShare struct {
	running int
	waiting []Bucket
}

// bucketEvents has one queue for the buckets that start a server and one for
// the others.
type bucketEvents struct{ servers, others chan Bucket }

// startsServer reports whether a match of b starts a server.
func startsServer(b Bucket) bool { return b.Mode == ModeFleetAllocation || b.Mode == "" }

func (e bucketEvents) queue(b Bucket) chan Bucket {
	if startsServer(b) {
		return e.servers
	}
	return e.others
}

// eventsBuffer is the bucket-event channel depth. Larger than the previous
// 64 so a momentary backlog doesn't force a drop; the consumer pool drains
// it fast enough under normal load. Drops are logged + metered.
const eventsBuffer = 1024
const listenerReconnectMaxBackoff = 30 * time.Second

// maxWaitingTickets is how many waiting tickets of a bucket the group formation
// sees. Newer ones wait until the older ones match, leave or expire.
const maxWaitingTickets = 1024

// maxClaimBatch ends a claim: it takes the groups in order until it has this
// many tickets. The time of a claim must be enough for all its groups.
const maxClaimBatch = 128

// maxClaimPasses is how many claims one event makes for a bucket.
const maxClaimPasses = 8

// settleTimeout is the time to give tickets back. It also applies when the
// server stops: a claim that is not given back blocks its tickets.
const settleTimeout = 10 * time.Second

// errNoRoom tells processBucket that a group went back to the queue because
// the backend had no room. Another claim would only take the same group.
var errNoRoom = errors.New("matchmaker: no room for the group")

// errClaimSpent tells processClaim that a group went back to the queue because
// its claim could end during one more server start. The next claim takes it.
var errClaimSpent = errors.New("matchmaker: not enough of the claim is left")

// Run drives the worker until ctx is cancelled. Returns only after every
// internal goroutine (listener, sweeper, consumer pool) has exited so the
// caller can deterministically drain the worker on shutdown.
func (w *Worker) Run(ctx context.Context) {
	events := bucketEvents{servers: make(chan Bucket, eventsBuffer), others: make(chan Bucket, eventsBuffer)}
	var wg sync.WaitGroup

	if l, ok := w.queue.(Listener); ok {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.runListener(ctx, l, events)
		}()
	}

	sweeper, _ := w.queue.(Sweeper)
	stats, _ := w.queue.(StatsLister)
	if w.cfg.QueueGauge == nil {
		stats = nil
	}
	if sweeper != nil || stats != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.runHousekeeping(ctx, sweeper, stats)
		}()
	}

	rested := bucketEvents{servers: make(chan Bucket), others: make(chan Bucket)}
	for range w.cfg.WorkerCount {
		wg.Go(func() { w.runConsumer(ctx, events.servers, rested.servers) })
		wg.Go(func() { w.runConsumer(ctx, events.others, rested.others) })
	}

	w.drain(ctx, events)
	t := time.NewTicker(w.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			w.notifies.Wait()
			return
		case <-t.C:
			w.drain(ctx, events)
		}
	}
}

// Tick performs one scan + dispatch pass synchronously (the listener and
// consumer pool are bypassed). Exposed for tests that want deterministic
// single-goroutine behavior.
func (w *Worker) Tick(ctx context.Context) error {
	defer w.notifies.Wait()
	buckets, err := w.queue.ListReadyBuckets(ctx)
	if err != nil {
		return fmt.Errorf("list buckets: %w", err)
	}
	for _, b := range buckets {
		if err := w.processBucket(ctx, b, newGroupWork()); err != nil && !errors.Is(err, context.Canceled) {
			w.log.Warn("matchmaker: bucket failed",
				"tenant_id", b.TenantID, "project_id", b.ProjectID,
				"region", b.Region, "game_mode", b.GameMode, "err", err)
		}
	}
	return nil
}

// fairOrder puts the first bucket of each tenant before the second bucket of
// any tenant, in a random order. game_mode is free text, so one tenant can
// have more buckets than the events channel holds.
func fairOrder(buckets []Bucket) []Bucket {
	rand.Shuffle(len(buckets), func(i, j int) { buckets[i], buckets[j] = buckets[j], buckets[i] }) //nolint:gosec // G404: the order is no secret
	seen := make(map[int64]int)
	turn := make(map[Bucket]int, len(buckets))
	for _, b := range buckets {
		turn[b] = seen[b.TenantID]
		seen[b.TenantID]++
	}
	slices.SortStableFunc(buckets, func(a, b Bucket) int { return cmp.Compare(turn[a], turn[b]) })
	return buckets
}

// drain enumerates ready buckets and hands each to the consumer pool. On a
// full events channel the bucket is dropped and metered — the next tick or
// notify will pick it up.
func (w *Worker) drain(ctx context.Context, events bucketEvents) {
	buckets, err := w.queue.ListReadyBuckets(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			w.log.Warn("matchmaker: drain list failed", "err", err)
		}
		return
	}
	dropped := 0
	for _, b := range fairOrder(buckets) {
		select {
		case events.queue(b) <- b:
		case <-ctx.Done():
			return
		default:
			dropped++
			if w.cfg.EventDropCounter != nil {
				w.cfg.EventDropCounter.Inc()
			}
		}
	}
	if dropped > 0 {
		w.log.Warn("matchmaker: buckets wait for the next drain (consumer pool saturated)",
			"dropped", dropped, "buckets", len(buckets))
	}
}

// runListener forwards NOTIFY events to the consumer pool until ctx is
// cancelled. Drops on a full channel; the fallback ticker covers the gap.
func (w *Worker) runListener(ctx context.Context, l Listener, events bucketEvents) {
	backoff := time.Second
	for {
		err := l.Listen(ctx, func(b Bucket) {
			select {
			case events.queue(b) <- b:
			case <-ctx.Done():
			default:
				w.dropEvent(b, "listener")
			}
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			w.log.Warn("matchmaker: listener disconnected", "err", err, "retry_in", backoff)
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		backoff *= 2
		if backoff > listenerReconnectMaxBackoff {
			backoff = listenerReconnectMaxBackoff
		}
	}
}

// runConsumer pulls buckets from events and processes them sequentially.
// One goroutine per pool slot; processBucket runs the full
// claim → allocate → commit pipeline. rested has the buckets of the tenants
// whose rest ended (see restAfter).
func (w *Worker) runConsumer(ctx context.Context, events <-chan Bucket, rested chan Bucket) {
	for {
		select {
		case <-ctx.Done():
			return
		case b := <-rested:
			w.consume(ctx, b, rested)
		case b := <-events:
			if w.tryAcquire(b) {
				w.consume(ctx, b, rested)
			}
		}
	}
}

// restAfter is how long a tenant leaves its consumer free after a search for
// groups. The time of a search grows with the square of the waiting tickets, and
// a search starts with each new ticket. Without a rest, one tenant could keep
// the processor and the database busy. A normal queue takes less than minSearch.
func restAfter(search time.Duration) time.Duration {
	const minSearch, factor = 20 * time.Millisecond, 4
	if search < minSearch {
		return 0
	}
	return factor * search
}

// consume serializes processBucket per bucket across the consumer pool: b is
// marked in flight by tryAcquire or finish.
// Two concurrent runs for one bucket would split its queued tickets across
// disjoint claims (neither side able to form a min-size group), deferring a
// formable match to the fallback tick; instead a duplicate event queues one
// rerun behind the in-flight run so no wakeup is lost. A tenant keeps its
// consumer while it has buckets that wait. In a rest, b stays in flight and the
// tenant keeps its share, but the consumer is free for the other tenants.
func (w *Worker) consume(ctx context.Context, b Bucket, rested chan Bucket) {
	for {
		work := newGroupWork()
		if err := w.processBucket(ctx, b, work); err != nil && !errors.Is(err, context.Canceled) {
			w.log.Warn("matchmaker: bucket failed",
				"tenant_id", b.TenantID, "project_id", b.ProjectID,
				"region", b.Region, "game_mode", b.GameMode, "err", err)
		}
		if rest := restAfter(work.searched); rest > 0 {
			time.AfterFunc(rest, func() {
				next, ok := w.finish(b)
				if !ok {
					return
				}
				select {
				case rested <- next:
				case <-ctx.Done():
				}
			})
			return
		}
		next, ok := w.finish(b)
		if !ok || ctx.Err() != nil {
			return
		}
		b = next
	}
}

// tryAcquire marks b in flight. When b is already in flight it coalesces the
// event into a single queued rerun and reports false. It also reports false when
// the tenant has its share of the consumers: b then waits for one of them.
func (w *Worker) tryAcquire(b Bucket) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, running := w.inflight[b]; running {
		w.inflight[b] = true
		return false
	}
	w.inflight[b] = false
	key := tenantPool{b.TenantID, startsServer(b)}
	share := w.shares[key]
	if share == nil {
		share = &tenantShare{}
		w.shares[key] = share
	}
	if share.running >= max(1, w.cfg.WorkerCount-1) {
		share.waiting = append(share.waiting, b)
		return false
	}
	share.running++
	return true
}

// finish releases b and returns the bucket that the consumer processes next, if
// the tenant has one. b itself waits again when a same-bucket event arrived
// mid-run.
func (w *Worker) finish(b Bucket) (next Bucket, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := tenantPool{b.TenantID, startsServer(b)}
	share := w.shares[key]
	if w.inflight[b] {
		share.waiting = append(share.waiting, b)
	} else {
		delete(w.inflight, b)
	}
	if len(share.waiting) == 0 {
		if share.running--; share.running == 0 {
			delete(w.shares, key)
		}
		return Bucket{}, false
	}
	next, share.waiting = share.waiting[0], share.waiting[1:]
	w.inflight[next] = false
	return next, true
}

// runHousekeeping runs the periodic stale-claim sweep and the queue-stats
// sample on a single SweepInterval ticker, so one background pass covers both
// rather than two independent scans of the tickets table on the same cadence.
// Either task may be nil (queue lacks the capability, or no gauge sink). Runs
// on a detached context per task so a request-scoped cancellation doesn't stop
// housekeeping mid-flight.
func (w *Worker) runHousekeeping(ctx context.Context, sweeper Sweeper, stats StatsLister) {
	t := time.NewTicker(w.cfg.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if sweeper != nil {
				w.sweepOnce(sweeper)
			}
			if stats != nil {
				if err := w.collect(context.Background(), stats); err != nil {
					w.log.Warn("matchmaker: queue stats sample failed", "err", err)
				}
			}
		}
	}
}

// sweepOnce releases claims whose lease has expired (crashed worker recovery).
// Runs on context.Background() with a per-call timeout so a request-scoped ctx
// cancellation doesn't stop the sweep mid-flight.
func (w *Worker) sweepOnce(s Sweeper) {
	sweepCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	n, err := s.SweepStaleClaims(sweepCtx, w.cfg.MaxAttempts)
	if err != nil {
		w.log.Warn("matchmaker: sweep stale claims failed", "err", err)
		return
	}
	if n > 0 {
		w.log.Info("matchmaker: swept stale claims", "released", n)
	}
}

// CollectStats samples the queue and pushes one gauge update synchronously.
// Exposed for tests; the background collector calls the same path. No-op when
// the queue isn't a StatsLister or no gauge sink is configured.
func (w *Worker) CollectStats(ctx context.Context) error {
	s, ok := w.queue.(StatsLister)
	if !ok || w.cfg.QueueGauge == nil {
		return nil
	}
	return w.collect(ctx, s)
}

func (w *Worker) collect(ctx context.Context, s StatsLister) error {
	sampleCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stats, err := s.QueueStats(sampleCtx)
	if err != nil {
		return err
	}
	w.cfg.QueueGauge.SetQueueStats(stats)
	return nil
}

// observeMatched records the queued→matched latency of every ticket in a
// just-committed group. CreatedAt is the DB-assigned enqueue time and now is
// the app clock, so a skew between the app host and the database host can push
// the delta negative; clamp to zero rather than corrupt the histogram with
// negative observations. (NTP keeps any residual skew far below the ~0.5s
// smallest bucket.)
func (w *Worker) observeMatched(group []*Ticket) {
	if w.cfg.TimeToMatch == nil {
		return
	}
	now := time.Now().UTC()
	for _, t := range group {
		seconds := now.Sub(t.CreatedAt).Seconds()
		if seconds < 0 {
			seconds = 0
		}
		w.cfg.TimeToMatch.Observe(seconds)
	}
}

func (w *Worker) processBucket(ctx context.Context, b Bucket, work *groupWork) error {
	if startsServer(b) && (w.alloc == nil || w.fleetMustWait(b)) {
		return nil
	}
	for range maxClaimPasses {
		more, err := w.processClaim(ctx, b, work)
		if err != nil || !more || ctx.Err() != nil {
			return err
		}
	}
	return nil
}

// processClaim forms the groups of the waiting tickets of b, claims the first
// of them, and matches them. It reports if there can be more groups. Tickets
// that fit no group are only read: a claim costs two writes for each ticket, and
// a pass starts with each new ticket.
func (w *Worker) processClaim(ctx context.Context, b Bucket, work *groupWork) (more bool, err error) {
	var claim *Claim
	allSettled := false
	defer func() {
		// One bad bucket must not stop the server for all tenants. The claim
		// then ends by time, which counts as an attempt for its tickets.
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
			return
		}
		if claim == nil || allSettled {
			return
		}
		settleCtx, cancel := settleContext(ctx)
		defer cancel()
		if rerr := w.queue.ReturnUnmatched(settleCtx, claim); rerr != nil {
			w.log.Warn("matchmaker: return unmatched failed", "err", rerr)
			more = false
		}
	}()

	started := time.Now()
	waiting, err := w.queue.ListWaiting(ctx, b, maxWaitingTickets)
	if err != nil {
		return false, fmt.Errorf("list waiting tickets: %w", err)
	}
	formed := formGroups(waiting, time.Now().UTC(), groupConfig{
		relaxAfter:       w.cfg.RelaxAfter,
		regionRelaxAfter: w.cfg.RegionRelaxAfter,
		queries:          w.parseQueries(waiting),
		onQueryReject:    w.countQueryReject,
		work:             work,
		stopped:          ctx.Err,
	})
	work.searched += time.Since(started)
	var wanted []int64
	taken := 0
	for ; taken < len(formed) && len(wanted) < maxClaimBatch; taken++ {
		wanted = append(wanted, ticketIDs(formed[taken])...)
	}
	if taken == 0 {
		return false, nil
	}
	claimEnds := time.Now().Add(w.cfg.ClaimTTL)
	claim, err = w.queue.ClaimBucket(ctx, b, len(wanted), w.cfg.ClaimTTL, wanted...)
	if err != nil {
		return false, fmt.Errorf("claim bucket: %w", err)
	}
	if claim == nil {
		return true, nil // Another worker took these groups.
	}
	// A player can leave, and another worker can take a ticket, after the read.
	groups := wholeGroups(formed[:taken], claim)

	tenantCtx := db.WithTenant(ctx, b.TenantID)
	tenantCtx = db.WithProject(tenantCtx, b.ProjectID)
	var firstErr error
	noRoom, spent := false, false
	settled := 0
	for i, group := range groups {
		settled += len(group)
		var gerr error
		switch b.Mode {
		case ModeMatchOnly:
			gerr = w.commitMatchOnly(ctx, tenantCtx, b, claim, group)
		case ModeGameSession:
			gerr = w.commitGameSession(ctx, tenantCtx, b, claim, group)
		case ModeFleetAllocation, "":
			if i > 0 && time.Until(claimEnds) < w.cfg.AllocateTimeout {
				if gerr = w.returnTickets(ctx, claim, ticketIDs(group)); gerr == nil {
					gerr = errClaimSpent
				}
				break
			}
			gerr = w.commitFleetAllocation(ctx, tenantCtx, b, claim, group)
		default:
			// Fail unknown-mode tickets through the attempt counter
			// rather than starving them silently.
			gerr = w.releaseOnError(ctx, claim, group, fmt.Errorf("no matching path for mode %q", b.Mode))
		}
		if errors.Is(gerr, errNoRoom) {
			noRoom = true
			continue
		}
		if errors.Is(gerr, errClaimSpent) {
			spent = true
			continue
		}
		if gerr != nil && firstErr == nil {
			firstErr = gerr
		}
	}
	allSettled = settled == len(claim.Tickets)
	more = (spent || taken < len(formed) || len(groups) < taken) && !noRoom
	return more, firstErr
}

// wholeGroups returns the groups whose tickets are all in the claim.
func wholeGroups(groups [][]*Ticket, claim *Claim) [][]*Ticket {
	claimed := make(map[int64]bool, len(claim.Tickets))
	for _, t := range claim.Tickets {
		claimed[t.ID] = true
	}
	return slices.DeleteFunc(groups, func(group []*Ticket) bool {
		return slices.ContainsFunc(group, func(t *Ticket) bool { return !claimed[t.ID] })
	})
}

// settleContext is for the writes that give tickets back. They must also run
// after ctx has ended.
func settleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
}

func (w *Worker) releaseTickets(ctx context.Context, claim *Claim, ids []int64) error {
	settleCtx, cancel := settleContext(ctx)
	defer cancel()
	return w.queue.ReleaseTickets(settleCtx, claim, ids, w.cfg.MaxAttempts)
}

func (w *Worker) returnTickets(ctx context.Context, claim *Claim, ids []int64) error {
	settleCtx, cancel := settleContext(ctx)
	defer cancel()
	return w.queue.ReturnTickets(settleCtx, claim, ids)
}

// parseQueries compiles each ticket's criteria once per bucket pass. The
// HTTP handler validates queries at creation, so a parse failure here is a
// legacy/corrupt row — degrade it to match-all rather than starving the
// ticket.
func (w *Worker) parseQueries(tickets []*Ticket) map[int64]query.Expr {
	out := make(map[int64]query.Expr, len(tickets))
	for _, t := range tickets {
		e, err := query.Parse(t.Query)
		if err != nil {
			w.log.Warn("matchmaker: stored query unparsable, treating as match-all",
				"ticket_id", t.ID, "err", err)
			e = query.MatchAll
		}
		out[t.ID] = e
	}
	return out
}

func (w *Worker) countQueryReject() {
	if w.cfg.QueryRejectCounter != nil {
		w.cfg.QueryRejectCounter.Inc()
	}
}

// ticketIDs projects a group onto the id list the queue subset calls take.
func ticketIDs(group []*Ticket) []int64 {
	ids := make([]int64, 0, len(group))
	for _, t := range group {
		ids = append(ids, t.ID)
	}
	return ids
}

// releaseOnError is the shared failure path for a claimed-but-uncommitted
// group: release its tickets (bumping allocation_attempts) and return the
// step error, folding in a release failure when one happens. When the server
// stops, the group did nothing wrong and goes back without an attempt.
func (w *Worker) releaseOnError(ctx context.Context, claim *Claim, group []*Ticket, err error) error {
	giveBack := w.releaseTickets
	if ctx.Err() != nil {
		giveBack = w.returnTickets
	}
	if relErr := giveBack(ctx, claim, ticketIDs(group)); relErr != nil {
		return fmt.Errorf("%w (and release tickets: %v)", err, relErr)
	}
	return err
}

// returnOnCapacity un-claims a group penalty-free after a transient
// capacity error: the tickets stay queued and rematch on a later pass, once
// the backend has room again. Terminal failure stays reserved for real
// errors — under the NOTIFY retry cadence a capacity error would otherwise
// exhaust MaxAttempts within milliseconds.
func (w *Worker) returnOnCapacity(ctx context.Context, claim *Claim, group []*Ticket, err error) error {
	if w.cfg.CapacityReturnCounter != nil {
		w.cfg.CapacityReturnCounter.Inc()
	}
	w.log.Warn("matchmaker: backend at capacity, group returned to queue", "err", err, "tickets", len(group))
	if retErr := w.returnTickets(ctx, claim, ticketIDs(group)); retErr != nil {
		return fmt.Errorf("return tickets after capacity error: %w", retErr)
	}
	return errNoRoom
}

// finalizeMatch persists the match, commits the claimed group, meters it, and
// fans out the matched event. Shared by the backend-free modes (match_only,
// game_session) whose commit tail is identical; the fleet path stays separate
// because it must reclaim its allocation on every failure branch. A commit
// error releases the group through the attempt counter (like every other
// failure branch) rather than un-claiming it penalty-free, so a persistently
// failing group eventually flips to 'failed' instead of looping forever.
func (w *Worker) finalizeMatch(ctx, tenantCtx context.Context, claim *Claim, group []*Ticket, match *Match) error {
	committed, err := w.commitResult(ctx, tenantCtx, claim, group, match)
	switch {
	case errors.Is(err, ErrShortCommit):
		// A member drifted after the claim. The commit rolled back; return
		// the survivors so they rematch without the canceller. The orphan
		// match row is harmless and GC'd by retention.
		return w.returnAfterShortCommit(ctx, claim, group)
	case err != nil:
		return w.releaseOnError(ctx, claim, group, fmt.Errorf("commit tickets: %w", err))
	case committed == 0:
		// Claim drifted in a cancel/sweep race. PostgreSQL rolls back
		// the match row with the tickets.
		return nil
	}
	if w.cfg.MatchCounter != nil {
		w.cfg.MatchCounter.Inc()
	}
	w.observeMatched(group)
	w.startNotify(ctx, tenantCtx, group, match)
	return nil
}

// returnAfterShortCommit meters a short commit and un-claims the group's
// survivors penalty-free so they rematch on the next pass. Terminal members
// among the ids are already un-queued and untouched.
func (w *Worker) returnAfterShortCommit(ctx context.Context, claim *Claim, group []*Ticket) error {
	if w.cfg.ShortCommitCounter != nil {
		w.cfg.ShortCommitCounter.Inc()
	}
	if err := w.returnTickets(ctx, claim, ticketIDs(group)); err != nil {
		return fmt.Errorf("return survivors after short commit: %w", err)
	}
	return nil
}

// commitMatchOnly resolves a group without any backend: mint a match id,
// persist the roster for poll recovery, flip the tickets, and fan the
// matched event. Delivery is best-effort — unlike fleet allocations there
// is no resource to reclaim, so the match stands even if nobody is
// connected.
func (w *Worker) commitMatchOnly(ctx, tenantCtx context.Context, b Bucket, claim *Claim, group []*Ticket) error {
	match, err := w.newMatch(b, group)
	if err != nil {
		return w.releaseOnError(ctx, claim, group, err)
	}
	return w.finalizeMatch(ctx, tenantCtx, claim, group, match)
}

// commitGameSession resolves a group by creating a game session: members
// are pre-seeded so a private session admits exactly the matched players,
// who then join/heartbeat with their own endpoints. A session orphaned by a
// commit race simply expires via its TTL.
func (w *Worker) commitGameSession(ctx, tenantCtx context.Context, b Bucket, claim *Claim, group []*Ticket) error {
	if w.cfg.Sessions == nil {
		return w.releaseOnError(ctx, claim, group, errors.New("no session creator configured"))
	}
	match, err := w.newMatch(b, group)
	if err != nil {
		return w.releaseOnError(ctx, claim, group, err)
	}
	players := make([]int64, 0, len(group))
	for _, t := range group {
		players = append(players, t.PlayerID)
	}
	// No resolution row: it exists to find a server after a crash, and a
	// session ends on its own. A project at its session limit would leave one
	// row for each pass.
	sessionID, joinCode, err := w.cfg.Sessions.CreateMatchSession(tenantCtx, b.ProjectID, b.GameMode, players)
	if errors.Is(err, ErrCapacity) {
		return w.returnOnCapacity(ctx, claim, group, err)
	}
	if err != nil {
		return w.releaseOnError(ctx, claim, group, fmt.Errorf("create session: %w", err))
	}
	match.SessionID = sessionID
	match.JoinCode = joinCode
	return w.finalizeMatch(ctx, tenantCtx, claim, group, match)
}

// fleetCapChecker is implemented by queues that enforce per-player fleet caps.
type fleetCapChecker interface {
	FleetCappedPlayers(ctx context.Context, playerIDs []int64) (hourly, unclaimed []int64, err error)
}

// holdCappedPlayers checks the per-player fleet caps before a server is
// started: the party queue skips the enqueue-time check, and the commit-time
// check runs only after the backend allocation. A player over the hourly cap
// pays an attempt, with its whole party entry; every other member goes back
// to the queue penalty-free. It reports whether it settled the group.
func (w *Worker) holdCappedPlayers(ctx, tenantCtx context.Context, claim *Claim, group []*Ticket) (bool, error) {
	checker, ok := w.queue.(fleetCapChecker)
	if !ok {
		return false, nil
	}
	ids := make([]int64, 0, len(group))
	for _, t := range group {
		ids = append(ids, t.PlayerID)
	}
	hourly, unclaimed, err := checker.FleetCappedPlayers(tenantCtx, ids)
	if err != nil {
		return true, w.releaseOnError(ctx, claim, group, fmt.Errorf("fleet cap check: %w", err))
	}
	if len(hourly) == 0 && len(unclaimed) == 0 {
		return false, nil
	}
	// The queue refuses to release or return a part of an entry.
	cappedEntries := make(map[int64]bool, len(hourly))
	for _, t := range group {
		if t.EntryID != 0 && slices.Contains(hourly, t.PlayerID) {
			cappedEntries[t.EntryID] = true
		}
	}
	var failing, waiting []*Ticket
	for _, t := range group {
		if cappedEntries[t.EntryID] || slices.Contains(hourly, t.PlayerID) {
			failing = append(failing, t)
			continue
		}
		waiting = append(waiting, t)
	}
	w.log.Warn("matchmaker: per-player fleet cap reached, no server started",
		"hourly_capped", len(hourly), "unclaimed_capped", len(unclaimed), "tickets", len(group))
	if len(failing) > 0 {
		if err := w.releaseTickets(ctx, claim, ticketIDs(failing)); err != nil {
			return true, fmt.Errorf("release capped tickets: %w", err)
		}
	}
	if len(waiting) > 0 {
		if err := w.returnTickets(ctx, claim, ticketIDs(waiting)); err != nil {
			return true, fmt.Errorf("return tickets after cap: %w", err)
		}
	}
	return true, errNoRoom
}

// abortedStartRecorder is implemented by queues that count, for the hourly
// cap, a server start whose tickets never committed.
type abortedStartRecorder interface {
	RecordAbortedFleetStart(ctx context.Context, claim *Claim, ticketIDs []int64, m *Match) error
}

// recordAbortedStart charges the hourly cap for a server that started but
// whose tickets did not commit. Without it a player could cancel, or drop
// party presence, during each allocation and start servers without limit.
func (w *Worker) recordAbortedStart(tenantCtx context.Context, claim *Claim, group []*Ticket, m *Match) {
	rec, ok := w.queue.(abortedStartRecorder)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(tenantCtx), 30*time.Second)
	defer cancel()
	if err := rec.RecordAbortedFleetStart(ctx, claim, ticketIDs(group), m); err != nil {
		w.log.Warn("matchmaker: aborted server start not recorded", "match_id", m.ID, "err", err)
	}
}

// commitFleetAllocation is the dedicated-server path: allocate first, then
// commit; a failed allocate releases the group, and an unclaimable
// allocation is returned to the fleet.
func (w *Worker) commitFleetAllocation(ctx, tenantCtx context.Context, b Bucket, claim *Claim, group []*Ticket) error {
	// An earlier group of this claim found no server.
	if w.fleetMustWait(b) {
		if err := w.returnTickets(ctx, claim, ticketIDs(group)); err != nil {
			return fmt.Errorf("return tickets of a fleet that waits: %w", err)
		}
		return errNoRoom
	}
	if held, err := w.holdCappedPlayers(ctx, tenantCtx, claim, group); held || err != nil {
		return err
	}
	match, err := w.newMatch(b, group)
	if err != nil {
		return w.releaseOnError(ctx, claim, group, err)
	}
	if err = w.beginResolution(tenantCtx, match); err != nil {
		return w.releaseOnError(ctx, claim, group, err)
	}
	allocateCtx, cancel := context.WithTimeout(tenantCtx, w.cfg.AllocateTimeout)
	defer cancel()
	alloc, err := w.alloc.Allocate(allocateCtx, fleet.AllocationRequest{
		TenantID:  b.TenantID,
		ProjectID: b.ProjectID,
		FleetID:   b.FleetID,
		Region:    b.Region,
		GameMode:  b.GameMode,
		Capacity:  len(group),
		Labels:    map[string]string{fleet.ResolutionLabel: match.ID},
	})
	if err != nil {
		w.endResolution(tenantCtx, match)
	}
	if err != nil && ctx.Err() == nil {
		w.waitForFleet(b)
	}
	// A project at its limit, a busy connection and a connection that changed
	// during the start wait like a full fleet.
	if errors.Is(err, fleet.ErrCapacity) || errors.Is(err, fleet.ErrLiveAllocationLimit) ||
		errors.Is(err, fleet.ErrConnectionBusy) || errors.Is(err, fleet.ErrConnectionChanged) {
		return w.returnOnCapacity(ctx, claim, group, err)
	}
	if err != nil {
		return w.releaseOnError(ctx, claim, group, fmt.Errorf("allocate: %w", err))
	}

	match.Address = alloc.Address
	match.Protocol = alloc.Protocol
	match.AllocationID = alloc.ID
	committed, err := w.commitResult(ctx, tenantCtx, claim, group, match)
	if errors.Is(err, ErrTooManyUnclaimedAllocations) {
		w.deallocateOrphan(tenantCtx, alloc, "allocation cap")
		return w.returnOnCapacity(ctx, claim, group, err)
	}
	if errors.Is(err, ErrFleetAllocationRateLimit) {
		// The hourly cap clears only as the window rolls: a penalty-free
		// requeue would start and end a server every pass.
		w.deallocateOrphan(tenantCtx, alloc, "hourly allocation cap")
		return w.releaseOnError(ctx, claim, group, err)
	}

	switch {
	case errors.Is(err, ErrShortCommit):
		// A member drifted after the claim. Reclaim the orphan server and
		// return the survivors penalty-free so they rematch next pass.
		w.recordAbortedStart(tenantCtx, claim, group, match)
		w.discardOrphanMatch(tenantCtx, alloc, match.ID, "short commit")
		return w.returnAfterShortCommit(ctx, claim, group)
	case err != nil:
		matched, readErr := w.didCommit(tenantCtx, group, match)
		if readErr != nil {
			// The server of a real match must not stop. If nobody uses this one,
			// the cleanup job stops it through its resolution row, and the claim
			// of the tickets ends on its own.
			return fmt.Errorf("commit tickets: %w (state not read: %w)", err, readErr)
		}
		if !matched {
			w.discardOrphanMatch(tenantCtx, alloc, match.ID, "commit error")
			// Release through the attempt counter instead of letting the group
			// be un-claimed penalty-free; otherwise a recurring commit error
			// re-allocates and re-fails forever, churning fleet servers.
			return w.releaseOnError(ctx, claim, group, fmt.Errorf("commit tickets: %w", err))
		}
		w.log.Warn("matchmaker: the match committed, but the answer of the commit was an error", "match_id", match.ID, "err", err)
	case committed == 0:
		w.recordAbortedStart(tenantCtx, claim, group, match)
		w.discardOrphanMatch(tenantCtx, alloc, match.ID, "claim drifted")
		return nil
	}
	if w.cfg.MatchCounter != nil {
		w.cfg.MatchCounter.Inc()
	}
	w.observeMatched(group)

	// A successful realtime delivery claims the lease. With no delivery the
	// allocation remains available for polling until match expiry, when the
	// matchmaker GC releases it.
	w.startNotify(ctx, tenantCtx, group, match)
	return nil
}

// didCommit tells if the tickets belong to the match after a commit that gave
// an error: the transaction can commit while its answer is lost. A commit takes
// all tickets of the group or none, so one ticket is enough.
func (w *Worker) didCommit(tenantCtx context.Context, group []*Ticket, match *Match) (bool, error) {
	var matchID string
	err := retryBriefly(tenantCtx, func(ctx context.Context) (err error) {
		matchID, err = w.queue.MatchOf(ctx, group[0].ID)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return matchID == match.ID, err
}

// retryBriefly runs f again after an error, for about 12 seconds. It also runs
// when the caller has stopped. ErrNotFound is an answer, not a fault.
func retryBriefly(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for wait := 100 * time.Millisecond; ; wait *= 3 {
		err := f(ctx)
		if err == nil || errors.Is(err, ErrNotFound) || wait > 10*time.Second {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

// newMatch mints a match record for the bucket's tickets.
func (w *Worker) newMatch(b Bucket, tickets []*Ticket) (*Match, error) {
	id, err := webutil.RandomHex("mm_", 8)
	if err != nil {
		return nil, fmt.Errorf("generate match id: %w", err)
	}
	roster := make([]RosterEntry, 0, len(tickets))
	for _, t := range tickets {
		roster = append(roster, RosterEntry{
			PlayerID:          t.PlayerID,
			PartyID:           t.PartyID,
			QueueEntryID:      t.EntryID,
			Region:            t.Region,
			StringProperties:  t.StringProperties,
			NumericProperties: t.NumericProperties,
			Attributes:        t.Attributes,
		})
	}
	match := &Match{
		ID:        id,
		TenantID:  b.TenantID,
		ProjectID: b.ProjectID,
		Mode:      b.Mode,
		FleetID:   b.FleetID,
		Roster:    roster,
		ExpiresAt: time.Now().UTC().Add(w.cfg.MatchTTL),
	}
	// P2P modes designate a host: the group is oldest-first, so the
	// longest-waiting player (tickets[0]) hosts. Fleet results have a
	// dedicated server, not a host player.
	if b.Mode != ModeFleetAllocation && len(tickets) > 0 {
		match.HostPlayerID = tickets[0].PlayerID
	}
	return match, nil
}

// deallocateOrphan releases an allocation we made but couldn't bind to any
// ticket. Runs on context.Background() so a cancelled request doesn't strand
// the resource. Reports whether the backend released it; errors are logged.
func (w *Worker) deallocateOrphan(ctx context.Context, alloc *fleet.Allocation, reason string) bool {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := w.alloc.Deallocate(cleanCtx, alloc.ID); err != nil {
		w.log.Warn("matchmaker: orphan deallocate failed",
			"reason", reason, "allocation_id", alloc.ID, "err", err)
		return false
	}
	w.log.Info("matchmaker: orphan allocation released", "reason", reason, "allocation_id", alloc.ID)
	return true
}

// discardOrphanMatch releases a server whose tickets never committed and drops
// the match row written just before the commit. That row is unclaimed and
// unexpired, so until it is gone it still counts against the player's live
// fleet-allocation cap — for the whole match TTL. When the backend release
// fails the row is kept, so GC retries the deallocation and the cap stays
// conservative in the meantime.
func (w *Worker) discardOrphanMatch(ctx context.Context, alloc *fleet.Allocation, matchID, reason string) {
	if !w.deallocateOrphan(ctx, alloc, reason) {
		return
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := w.queue.DeleteUnclaimedMatch(cleanCtx, matchID); err != nil {
		w.log.Warn("matchmaker: orphan match delete failed",
			"reason", reason, "match_id", matchID, "err", err)
	}
}

// matchedEventType is the realtime envelope type for committed matches.
const matchedEventType = "matchmaker_matched"

// matchedPayload is the matchmaker_matched envelope body. Address/protocol
// are set for fleet_allocation, session/join code for game_session,
// host_player_id for the P2P modes.
type matchedPayload struct {
	TicketID     int64         `json:"ticket_id"`
	MatchID      string        `json:"match_id"`
	Mode         Mode          `json:"mode"`
	Address      string        `json:"address,omitempty"`
	ProtocolHint string        `json:"protocol_hint,omitempty"`
	SessionID    string        `json:"session_id,omitempty"`
	JoinCode     string        `json:"join_code,omitempty"`
	HostPlayerID int64         `json:"host_player_id,omitempty"`
	Users        []RosterEntry `json:"users"`
}

// startNotify sends the match events in the background, because a socket that
// its client does not read must not hold a consumer slot.
func (w *Worker) startNotify(ctx, tenantCtx context.Context, tickets []*Ticket, match *Match) {
	w.notifies.Go(func() { w.notifyAndClaim(ctx, tenantCtx, tickets, match) })
}

func (w *Worker) notifyAndClaim(ctx, tenantCtx context.Context, tickets []*Ticket, match *Match) {
	if w.notifyMatched(ctx, tickets, match) == 0 {
		return
	}
	// The players have the address. Without the claim, the cleanup job stops the
	// server while they play.
	var claimed *Match
	err := retryBriefly(tenantCtx, func(ctx context.Context) (err error) {
		claimed, err = w.queue.ClaimMatch(ctx, match.ID)
		return err
	})
	if err != nil {
		w.log.Warn("matchmaker: record realtime claim failed", "match_id", match.ID, "err", err)
		return
	}
	match.ClaimedAt = claimed.ClaimedAt
}

// notifyMatched pushes matchmaker_matched to each rostered player and
// returns the number of successful deliveries. It uses Send, not Push: a
// delivery claims the match, and a relay to another host cannot confirm
// delivery. A player on another host polls its ticket, which claims the match.
// It sends to all players at the same time, so one slow socket delays no other.
func (w *Worker) notifyMatched(ctx context.Context, tickets []*Ticket, match *Match) int {
	if w.hub == nil {
		return 0
	}
	var delivered atomic.Int64
	var sends sync.WaitGroup
	for _, t := range tickets {
		p, _ := json.Marshal(matchedPayload{
			TicketID:     t.ID,
			MatchID:      match.ID,
			Mode:         match.Mode,
			Address:      match.Address,
			ProtocolHint: match.Protocol,
			SessionID:    match.SessionID,
			JoinCode:     match.JoinCode,
			HostPlayerID: match.HostPlayerID,
			Users:        match.Roster,
		})
		sends.Go(func() {
			err := w.hub.Send(ctx, t.TenantID, t.PlayerID, realtime.Message{
				Type:    matchedEventType,
				Payload: p,
			})
			switch {
			case err == nil:
				delivered.Add(1)
			case errors.Is(err, realtime.ErrNotConnected):
				w.log.Info("matchmaker: notify skipped (client not connected)",
					"tenant_id", t.TenantID, "player_id", t.PlayerID)
			default:
				w.log.Warn("matchmaker: notify failed",
					"tenant_id", t.TenantID, "player_id", t.PlayerID, "err", err)
			}
		})
	}
	sends.Wait()
	return int(delivered.Load())
}

func (w *Worker) dropEvent(b Bucket, source string) {
	if w.cfg.EventDropCounter != nil {
		w.cfg.EventDropCounter.Inc()
	}
	// Debug: a busy queue drops many events each second, and the metric counts
	// them. The next drain handles the bucket.
	w.log.Debug("matchmaker: bucket event dropped (consumer pool saturated)",
		"source", source, "tenant_id", b.TenantID, "project_id", b.ProjectID,
		"region", b.Region, "game_mode", b.GameMode)
}

type atomicMatchCommitter interface {
	CommitMatch(context.Context, *Claim, []int64, *Match) (int64, error)
}

func (w *Worker) commitResult(ctx, tenantCtx context.Context, claim *Claim, group []*Ticket, m *Match) (int64, error) {
	if q, ok := w.queue.(atomicMatchCommitter); ok {
		return q.CommitMatch(tenantCtx, claim, ticketIDs(group), m)
	}
	if err := w.queue.CreateMatch(tenantCtx, m); err != nil {
		return 0, err
	}
	return w.queue.CommitTickets(ctx, claim, ticketIDs(group), m.ID, m.Address, m.Protocol)
}

// endResolution drops the resolution row after a start that made no server. The
// cleanup job drops a row that stays because of an error here.
func (w *Worker) endResolution(ctx context.Context, m *Match) {
	q, ok := w.queue.(interface {
		EndResolution(context.Context, *Match) error
	})
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := q.EndResolution(ctx, m); err != nil {
		w.log.Warn("matchmaker: resolution of a failed start not deleted", "match_id", m.ID, "err", err)
	}
}

func (w *Worker) beginResolution(ctx context.Context, m *Match) error {
	if q, ok := w.queue.(interface {
		BeginResolution(context.Context, *Match) error
	}); ok {
		// The commit deletes the row. A row that is left names a start whose
		// server nobody uses, and the cleanup job stops it after this time.
		start := *m
		start.ExpiresAt = time.Now().UTC().Add(max(15*time.Minute, 3*w.cfg.ClaimTTL))
		return q.BeginResolution(ctx, &start)
	}
	return nil
}
