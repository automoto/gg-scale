package matchmaker

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// MemQueue is an in-memory Queue used by worker tests and as a stand-in for
// local-only dev. Not safe for production: state vanishes on restart.
type MemQueue struct {
	mu       sync.Mutex
	nextID   int64
	tickets  map[int64]*memTicket
	matches  map[string]*Match
	failures FailureRecorder
}

// memTicket is the internal storage row. The exported Ticket is constructed
// by cloning out of this on read.
type memTicket struct {
	Ticket
	claimID            string
	claimExpiresAt     time.Time
	allocationAttempts int
}

// NewMemQueue returns an empty in-memory queue.
func NewMemQueue() *MemQueue {
	return &MemQueue{tickets: make(map[int64]*memTicket), matches: make(map[string]*Match)}
}

// WithFailureRecorder wires a hook that counts tickets flipped to 'failed' by
// reason, mirroring PGQueue. Returns the queue for chaining.
func (q *MemQueue) WithFailureRecorder(r FailureRecorder) *MemQueue {
	q.failures = r
	return q
}

// recordFailures reports n tickets flipped to 'failed' for the given reason.
func (q *MemQueue) recordFailures(reason string, n int) {
	if q.failures != nil && n > 0 {
		q.failures.MatchmakerTicketFailure(reason, n)
	}
}

// CreateMatch stores a committed match result.
func (q *MemQueue) CreateMatch(_ context.Context, m *Match) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.matches[m.ID] = cloneMatch(m)
	return nil
}

// DeleteUnclaimedMatch drops an unclaimed match whose tickets never committed.
func (q *MemQueue) DeleteUnclaimedMatch(_ context.Context, id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if m, ok := q.matches[id]; ok && m.ClaimedAt.IsZero() {
		delete(q.matches, id)
	}
	return nil
}

// GetMatch returns the match by id for the tenant on ctx.
func (q *MemQueue) GetMatch(ctx context.Context, id string) (*Match, error) {
	tenantID, err := tenantFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	m, ok := q.matches[id]
	if !ok || m.TenantID != tenantID {
		return nil, ErrNotFound
	}
	return cloneMatch(m), nil
}

// MatchOf returns the match id of a ticket, "" when it has none.
func (q *MemQueue) MatchOf(_ context.Context, ticketID int64) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tickets[ticketID]
	if !ok {
		return "", ErrNotFound
	}
	return t.MatchID, nil
}

// ClaimMatch atomically claims and returns an unexpired tenant match.
func (q *MemQueue) ClaimMatch(ctx context.Context, id string) (*Match, error) {
	tenantID, err := tenantFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	m, ok := q.matches[id]
	if !ok || m.TenantID != tenantID || !m.ExpiresAt.After(time.Now().UTC()) {
		return nil, ErrNotFound
	}
	if m.ClaimedAt.IsZero() {
		m.ClaimedAt = time.Now().UTC()
	}
	return cloneMatch(m), nil
}

func cloneMatch(m *Match) *Match {
	dup := *m
	dup.Roster = append([]RosterEntry(nil), m.Roster...)
	return &dup
}

// Enqueue inserts a queued ticket and returns the persisted view. One active
// (queued) ticket per player per project is enforced under the queue lock,
// mirroring the Postgres partial unique index.
func (q *MemQueue) Enqueue(_ context.Context, req EnqueueRequest) (*Ticket, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range q.tickets {
		if t.PartyID != 0 && t.Status == StatusQueued && t.TenantID == req.TenantID && t.ProjectID == req.ProjectID && t.PlayerID == req.PlayerID {
			return nil, ErrPartyMember
		}
	}
	return q.enqueue(req)
}
func (q *MemQueue) enqueue(req EnqueueRequest) (*Ticket, error) {
	req.normalize()
	for _, t := range q.tickets {
		if t.Status != StatusQueued || t.TenantID != req.TenantID || t.ProjectID != req.ProjectID || t.PlayerID != req.PlayerID {
			continue
		}
		// An expired-but-unswept ticket must not block re-queuing; TTL-expire
		// it here as the sweeper would, mirroring the Postgres enqueue path.
		// Claimed tickets are left for the claim path to settle.
		if t.claimID == "" && expired(&t.Ticket) {
			t.Status = StatusFailed
			t.FailureReason = failureReasonExpired
			q.recordFailures(failureReasonExpired, 1)
			continue
		}
		return nil, &TicketActiveError{ActiveTicketID: t.ID}
	}
	q.nextID++
	t := &memTicket{
		Ticket: Ticket{
			ID:                q.nextID,
			EntryID:           q.nextID,
			TenantID:          req.TenantID,
			ProjectID:         req.ProjectID,
			FleetID:           req.FleetID,
			PlayerID:          req.PlayerID,
			Mode:              req.Mode,
			Region:            req.Region,
			GameMode:          req.GameMode,
			Attributes:        req.Attributes,
			MinCount:          req.MinCount,
			MaxCount:          req.MaxCount,
			CountMultiple:     req.CountMultiple,
			AllowCrossRegion:  req.AllowCrossRegion,
			Query:             req.Query,
			StringProperties:  req.StringProperties,
			NumericProperties: req.NumericProperties,
			Status:            StatusQueued,
			CreatedAt:         time.Now().UTC(),
			ExpiresAt:         req.ExpiresAt,
		},
	}
	q.tickets[t.ID] = t
	return cloneTicket(&t.Ticket), nil
}

// expired reports whether the ticket's TTL has lapsed.
func expired(t *Ticket) bool {
	return t.ExpiresAt != nil && t.ExpiresAt.Before(time.Now().UTC())
}

// Get returns a tenant-scoped view of the ticket. The tenant id is read
// from ctx via db.TenantFromContext, mirroring the Postgres RLS path.
func (q *MemQueue) Get(ctx context.Context, id, playerID int64) (*Ticket, error) {
	tenantID, err := tenantFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tickets[id]
	if !ok || t.TenantID != tenantID || t.PlayerID != playerID {
		return nil, ErrNotFound
	}
	return cloneTicket(&t.Ticket), nil
}

// Cancel marks a queued ticket as cancelled. Returns ErrAlreadyTerminal when
// the ticket has already reached matched/cancelled/failed. Cancelling a
// claimed ticket clears the claim cols too, so the worker's CommitClaim
// finds zero rows and deallocates the orphan.
func (q *MemQueue) Cancel(ctx context.Context, id, playerID int64) error {
	tenantID, err := tenantFromCtx(ctx)
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tickets[id]
	if !ok || t.TenantID != tenantID || t.PlayerID != playerID {
		return ErrNotFound
	}
	if t.PartyID != 0 {
		return ErrPartyTicket
	}
	if t.Status != StatusQueued {
		return ErrAlreadyTerminal
	}
	t.Status = StatusCancelled
	t.claimID = ""
	t.claimExpiresAt = time.Time{}
	return nil
}

// ListReadyBuckets returns every bucket that currently holds unclaimed
// queued tickets. Region is a bucket dimension only for fleet_allocation;
// non-fleet buckets mix regions and the worker applies the soft-region
// rules in Go.
func (q *MemQueue) ListReadyBuckets(_ context.Context) ([]Bucket, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	counts := make(map[Bucket]int)
	for _, t := range q.tickets {
		if t.Status != StatusQueued || t.claimID != "" || expired(&t.Ticket) {
			continue
		}
		counts[bucketKey(&t.Ticket)]++
	}
	out := make([]Bucket, 0, len(counts))
	for b := range counts {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantID != out[j].TenantID {
			return out[i].TenantID < out[j].TenantID
		}
		if out[i].ProjectID != out[j].ProjectID {
			return out[i].ProjectID < out[j].ProjectID
		}
		if out[i].Mode != out[j].Mode {
			return out[i].Mode < out[j].Mode
		}
		if out[i].FleetID != out[j].FleetID {
			return out[i].FleetID < out[j].FleetID
		}
		if out[i].Region != out[j].Region {
			return out[i].Region < out[j].Region
		}
		return out[i].GameMode < out[j].GameMode
	})
	return out, nil
}

// bucketKey maps a ticket to its bucket, blanking region for non-fleet
// modes (soft-region grouping happens in the worker).
func bucketKey(t *Ticket) Bucket {
	region := t.Region
	if t.Mode != ModeFleetAllocation {
		region = ""
	}
	return Bucket{TenantID: t.TenantID, ProjectID: t.ProjectID, Mode: t.Mode, FleetID: t.FleetID, Region: region, GameMode: t.GameMode}
}

// ListWaiting returns up to max unclaimed tickets of the bucket, oldest first.
func (q *MemQueue) ListWaiting(_ context.Context, bucket Bucket, max int) ([]*Ticket, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []*Ticket
	for _, t := range q.waiting(bucket) {
		if len(out) == max {
			break
		}
		out = append(out, cloneTicket(&t.Ticket))
	}
	return out, nil
}

// waiting returns the unclaimed tickets of the bucket, oldest first. The caller
// holds mu.
func (q *MemQueue) waiting(bucket Bucket) []*memTicket {
	candidates := make([]*memTicket, 0)
	for _, t := range q.tickets {
		if t.Status != StatusQueued || t.claimID != "" || expired(&t.Ticket) {
			continue
		}
		if bucketKey(&t.Ticket) != bucket {
			continue
		}
		candidates = append(candidates, t)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].CreatedAt.Equal(candidates[j].CreatedAt) {
			return candidates[i].ID < candidates[j].ID
		}
		return candidates[i].CreatedAt.Before(candidates[j].CreatedAt)
	})
	return candidates
}

// ClaimBucket stakes a claim on up to max complete entries, oldest first. Returns nil when nothing was claimable.
func (q *MemQueue) ClaimBucket(_ context.Context, bucket Bucket, max int, ttl time.Duration, only ...int64) (*Claim, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	candidates := q.waiting(bucket)
	if len(only) > 0 {
		candidates = slices.DeleteFunc(candidates, func(t *memTicket) bool { return !slices.Contains(only, t.ID) })
	}
	var taken []*memTicket
	entries := map[int64]bool{}
	for _, t := range candidates {
		if !entries[t.EntryID] && len(entries) >= max {
			continue
		}
		complete := true
		for _, m := range q.tickets {
			if m.EntryID == t.EntryID && (m.Status != StatusQueued || m.claimID != "" || expired(&m.Ticket)) {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		entries[t.EntryID] = true
		taken = append(taken, t)
	}
	if len(taken) == 0 {
		return nil, nil
	}
	claimID := uuid.NewString()
	expires := time.Now().UTC().Add(ttl)
	out := make([]*Ticket, 0, len(taken))
	for _, t := range taken {
		t.claimID = claimID
		t.claimExpiresAt = expires
		out = append(out, cloneTicket(&t.Ticket))
	}
	return &Claim{ID: claimID, Tickets: out}, nil
}

// CommitTickets flips the given still-queued claim tickets to 'matched' with
// the match id, address + protocol hint, all-or-none: a full commit returns
// (len, nil), a fully drifted claim returns (0, nil), and a partial commit
// flips nothing and returns the would-be count with ErrShortCommit.
func (q *MemQueue) CommitTickets(_ context.Context, claim *Claim, ticketIDs []int64, matchID, matchAddress, matchProtocol string) (int64, error) {
	if claim == nil || claim.ID == "" || len(ticketIDs) == 0 {
		return 0, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.wholeEntries(ticketIDs) {
		return 0, ErrShortCommit
	}
	var committable int64
	for _, id := range ticketIDs {
		if t, ok := q.tickets[id]; ok && t.claimID == claim.ID && t.Status == StatusQueued && t.claimExpiresAt.After(time.Now()) && !expired(&t.Ticket) {
			committable++
		}
	}
	if committable == 0 {
		return 0, nil
	}
	if committable != int64(len(ticketIDs)) {
		return committable, ErrShortCommit
	}
	now := time.Now().UTC()
	for _, id := range ticketIDs {
		t := q.tickets[id]
		t.Status = StatusMatched
		t.MatchID = matchID
		t.MatchAddress = matchAddress
		t.MatchProtocol = matchProtocol
		t.MatchedAt = &now
		t.claimID = ""
		t.claimExpiresAt = time.Time{}
	}
	return committable, nil
}

// ReleaseTickets clears the claim on the given tickets, bumps attempts, and
// flips to 'failed' at the cap.
func (q *MemQueue) ReleaseTickets(_ context.Context, claim *Claim, ticketIDs []int64, maxAttempts int) error {
	if claim == nil || claim.ID == "" || len(ticketIDs) == 0 {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.wholeEntries(ticketIDs) {
		return ErrShortCommit
	}
	var failed int
	for _, id := range ticketIDs {
		t, ok := q.tickets[id]
		if !ok || t.claimID != claim.ID || t.Status != StatusQueued {
			continue
		}
		t.allocationAttempts++
		t.claimID = ""
		t.claimExpiresAt = time.Time{}
		if t.allocationAttempts >= maxAttempts {
			t.Status = StatusFailed
			t.FailureReason = failureReasonAttemptsExhausted
			failed++
		}
	}
	q.recordFailures(failureReasonAttemptsExhausted, failed)
	return nil
}

// ReturnUnmatched un-claims whatever the claim still holds without penalty.
func (q *MemQueue) ReturnUnmatched(_ context.Context, claim *Claim) error {
	if claim == nil || claim.ID == "" {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range q.tickets {
		if t.claimID != claim.ID || t.Status != StatusQueued {
			continue
		}
		t.claimID = ""
		t.claimExpiresAt = time.Time{}
	}
	return nil
}

// ReturnTickets un-claims the given still-queued claim tickets without
// penalty (short-commit survivors).
func (q *MemQueue) ReturnTickets(_ context.Context, claim *Claim, ticketIDs []int64) error {
	if claim == nil || claim.ID == "" || len(ticketIDs) == 0 {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.wholeEntries(ticketIDs) {
		return ErrShortCommit
	}
	for _, id := range ticketIDs {
		t, ok := q.tickets[id]
		if !ok || t.claimID != claim.ID || t.Status != StatusQueued {
			continue
		}
		t.claimID = ""
		t.claimExpiresAt = time.Time{}
	}
	return nil
}

// SweepStaleClaims releases every expired claim. MemQueue implements Sweeper
// for symmetry with PGQueue and for cleanup tests.
func (q *MemQueue) SweepStaleClaims(_ context.Context, maxAttempts int) (int64, error) {
	now := time.Now().UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	var releasedClaims int64
	var expiredFailed, attemptsFailed int
	for _, t := range q.tickets {
		if t.Status != StatusQueued {
			continue
		}
		// Phase 1: release claims whose lease has expired (mirror
		// SweepStaleMatchmakerClaims): bump attempts, fail at the cap.
		if t.claimID != "" {
			if !t.claimExpiresAt.Before(now) {
				continue
			}
			t.allocationAttempts++
			t.claimID = ""
			t.claimExpiresAt = time.Time{}
			releasedClaims++
			if t.allocationAttempts >= maxAttempts {
				t.Status = StatusFailed
				t.FailureReason = failureReasonAttemptsExhausted
				attemptsFailed++
				continue
			}
		}
		// Phase 2: TTL expiry of unclaimed queued tickets, including the ones
		// just released above (mirror ExpireMatchmakerTickets).
		if expired(&t.Ticket) {
			t.Status = StatusFailed
			t.FailureReason = failureReasonExpired
			expiredFailed++
		}
	}
	q.recordFailures(failureReasonExpired, expiredFailed)
	q.recordFailures(failureReasonAttemptsExhausted, attemptsFailed)
	return releasedClaims + int64(expiredFailed), nil
}

// QueueStats returns a cross-tenant sample of queue depth and oldest-ticket
// age per (mode, region) bucket, mirroring PGQueue for local dev and unit
// tests. Region is blanked for non-fleet modes. game_mode is deliberately not
// a dimension: it is free text and would make the gauge series unbounded.
func (q *MemQueue) QueueStats(_ context.Context) ([]BucketStat, error) {
	now := time.Now().UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	type key struct{ mode, region string }
	depth := make(map[key]int64)
	oldest := make(map[key]time.Time)
	for _, t := range q.tickets {
		if t.Status != StatusQueued || t.claimID != "" || expired(&t.Ticket) {
			continue
		}
		region := t.Region
		if t.Mode != ModeFleetAllocation {
			region = ""
		}
		k := key{string(t.Mode), region}
		depth[k]++
		if o, ok := oldest[k]; !ok || t.CreatedAt.Before(o) {
			oldest[k] = t.CreatedAt
		}
	}
	out := make([]BucketStat, 0, len(depth))
	for k, d := range depth {
		out = append(out, BucketStat{
			Mode:             k.mode,
			Region:           k.region,
			Depth:            d,
			OldestAgeSeconds: now.Sub(oldest[k]).Seconds(),
		})
	}
	return out, nil
}

func cloneTicket(t *Ticket) *Ticket {
	dup := *t
	if t.Attributes != nil {
		dup.Attributes = append([]byte(nil), t.Attributes...)
	}
	if t.StringProperties != nil {
		dup.StringProperties = make(map[string]string, len(t.StringProperties))
		for k, v := range t.StringProperties {
			dup.StringProperties[k] = v
		}
	}
	if t.NumericProperties != nil {
		dup.NumericProperties = make(map[string]float64, len(t.NumericProperties))
		for k, v := range t.NumericProperties {
			dup.NumericProperties[k] = v
		}
	}
	if t.MatchedAt != nil {
		v := *t.MatchedAt
		dup.MatchedAt = &v
	}
	if t.ExpiresAt != nil {
		v := *t.ExpiresAt
		dup.ExpiresAt = &v
	}
	return &dup
}

// EnqueueEntry inserts an indivisible party snapshot for in-memory workers.
func (q *MemQueue) EnqueueEntry(_ context.Context, partyID int64, requests []EnqueueRequest) ([]*Ticket, error) {
	if partyID <= 0 || len(requests) == 0 || len(requests) > 8 {
		return nil, ErrShortCommit
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []*Ticket
	for i := range requests {
		requests[i].normalize()
	}
	for _, req := range requests {
		if !sameEntrySettings(req, requests[0]) {
			return nil, ErrShortCommit
		}
		if req.TenantID != requests[0].TenantID || req.ProjectID != requests[0].ProjectID {
			return nil, ErrNotFound
		}
	}
	for _, req := range requests {
		ticket, err := q.enqueue(req)
		if err != nil {
			for _, t := range out {
				delete(q.tickets, t.ID)
			}
			return nil, err
		}
		out = append(out, ticket)
	}
	for _, t := range out {
		t.EntryID = out[0].ID
		t.PartyID = partyID
		q.tickets[t.ID].EntryID = t.EntryID
		q.tickets[t.ID].PartyID = partyID
	}
	return out, nil
}

func (q *MemQueue) wholeEntries(ids []int64) bool {
	selected := map[int64]bool{}
	entries := map[int64]bool{}
	for _, id := range ids {
		if selected[id] {
			return false
		}
		selected[id] = true
		if t := q.tickets[id]; t != nil {
			entries[t.EntryID] = true
		}
	}
	for _, t := range q.tickets {
		if t.EntryID != 0 && entries[t.EntryID] && !selected[t.ID] {
			return false
		}
	}
	return true
}

func sameEntrySettings(a, b EnqueueRequest) bool {
	if (a.ExpiresAt == nil) != (b.ExpiresAt == nil) {
		return false
	}
	if a.ExpiresAt != nil && !a.ExpiresAt.Equal(*b.ExpiresAt) {
		return false
	}
	return a.Mode == b.Mode && a.FleetID == b.FleetID && a.Region == b.Region && a.GameMode == b.GameMode && a.MinCount == b.MinCount && a.MaxCount == b.MaxCount && a.CountMultiple == b.CountMultiple && a.AllowCrossRegion == b.AllowCrossRegion && a.Query == b.Query
}
