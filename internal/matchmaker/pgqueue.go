package matchmaker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/party"
	"github.com/automoto/gg-scale/internal/webutil"
)

const notifyChannel = "matchmaker_ticket"

// notifyDebounce coalesces post-commit wakeups to at most one per enqueuing
// player per interval, so one client's enqueue churn can't spam NOTIFYs while
// a second player joining the bucket still wakes the worker. Kept well under
// the worker's fallback ticker (default 5s).
const notifyDebounce = 100 * time.Millisecond

// PGQueue is the production Queue, backed by Postgres. Tenant-scoped reads
// (Enqueue, Get, Cancel) run inside db.Pool.Q so RLS receives app.tenant_id;
// privileged paths called by the worker run inside db.Pool.BootstrapQ.
type PGQueue struct {
	pool                    *db.Pool
	failures                FailureRecorder
	notify                  *notifyLimiter
	maxUnclaimedFleetAllocs int
	partyEvents             party.Pusher
	// maxFleetAllocsPerHour caps the fleet servers one player may start in a
	// rolling hour, claimed or not. 0 disables it.
	maxFleetAllocsPerHour int
}

// defaultMaxUnclaimedFleetAllocs caps the concurrent unclaimed fleet
// allocations one player may hold. Small by design: a legit player claims a
// match promptly, so a handful of outstanding unclaimed allocations is already
// generous, while the cap denies the abandon-loop hoarding vector.
const defaultMaxUnclaimedFleetAllocs = 3

// defaultMaxFleetAllocsPerHour caps the dedicated servers one player may start
// in a rolling hour. One every three minutes covers real play.
const defaultMaxFleetAllocsPerHour = 20

// NewPGQueue returns a Queue backed by the given pool.
func NewPGQueue(pool *db.Pool) *PGQueue {
	return &PGQueue{
		pool:                    pool,
		notify:                  newNotifyLimiter(notifyDebounce),
		maxUnclaimedFleetAllocs: defaultMaxUnclaimedFleetAllocs,
		maxFleetAllocsPerHour:   defaultMaxFleetAllocsPerHour,
	}
}

// WithMaxUnclaimedFleetAllocations overrides the per-player cap on concurrent
// unclaimed fleet allocations. A value <= 0 disables the cap. Returns the queue
// for chaining.
func (q *PGQueue) WithMaxUnclaimedFleetAllocations(n int) *PGQueue {
	q.maxUnclaimedFleetAllocs = n
	return q
}

// WithMaxFleetAllocationsPerHour overrides the per-player cap on fleet servers
// started in a rolling hour. A value <= 0 disables the cap.
func (q *PGQueue) WithMaxFleetAllocationsPerHour(n int) *PGQueue {
	q.maxFleetAllocsPerHour = n
	return q
}

// fleetCapsOn reports whether any per-player fleet cap is configured.
func (q *PGQueue) fleetCapsOn() bool {
	return q.maxUnclaimedFleetAllocs > 0 || q.maxFleetAllocsPerHour > 0
}

// FleetCappedPlayers reports which of playerIDs are at the hourly cap and
// which at the unclaimed cap. It takes no lock: the worker calls it before
// allocating, and reserveFleetCap at commit stays the authoritative check.
// ctx must carry the tenant.
func (q *PGQueue) FleetCappedPlayers(ctx context.Context, playerIDs []int64) (hourly, unclaimed []int64, err error) {
	if !q.fleetCapsOn() || len(playerIDs) == 0 {
		return nil, nil, nil
	}
	err = q.pool.Q(ctx, func(tx pgx.Tx) error {
		gen := sqlcgen.New(tx)
		for _, id := range playerIDs {
			switch cerr := q.checkPlayerFleetCaps(ctx, gen, id); {
			case errors.Is(cerr, ErrFleetAllocationRateLimit):
				hourly = append(hourly, id)
			case errors.Is(cerr, ErrTooManyUnclaimedAllocations):
				unclaimed = append(unclaimed, id)
			case cerr != nil:
				return cerr
			}
		}
		return nil
	})
	return hourly, unclaimed, err
}

// checkPlayerFleetCaps applies both per-player fleet caps. The caller holds
// the player's fleet-allocation advisory lock.
func (q *PGQueue) checkPlayerFleetCaps(ctx context.Context, gen *sqlcgen.Queries, playerID int64) error {
	if q.maxUnclaimedFleetAllocs > 0 {
		live, err := gen.CountPlayerLiveFleetAllocations(ctx, playerID)
		if err != nil {
			return err
		}
		if live >= int64(q.maxUnclaimedFleetAllocs) {
			return ErrTooManyUnclaimedAllocations
		}
	}
	if q.maxFleetAllocsPerHour > 0 {
		recent, err := gen.CountPlayerFleetAllocationsLastHour(ctx, playerID)
		if err != nil {
			return err
		}
		if recent >= int64(q.maxFleetAllocsPerHour) {
			return ErrFleetAllocationRateLimit
		}
	}
	return nil
}

// ticketNotifyPayload is the matchmaker_ticket NOTIFY body. Its shape mirrors
// what the (now removed) matchmaking_tickets_notify trigger emitted so the
// Listen consumer is unchanged.
type ticketNotifyPayload struct {
	TenantID  int64  `json:"tenant_id"`
	ProjectID int64  `json:"project_id"`
	Mode      string `json:"mode"`
	FleetID   *int64 `json:"fleet_id"`
	Region    string `json:"region"`
	GameMode  string `json:"game_mode"`
}

// WithFailureRecorder wires a hook that counts tickets flipped to 'failed' by
// reason. Returns the queue for chaining. Passing nil (or never calling it)
// leaves failure metering disabled.
func (q *PGQueue) WithFailureRecorder(r FailureRecorder) *PGQueue {
	q.failures = r
	return q
}

// WithPartyEvents sends party_changed after a commit that changed a party,
// and lets the party sweep send its events. Returns the queue for chaining.
func (q *PGQueue) WithPartyEvents(p party.Pusher) *PGQueue {
	q.partyEvents = p
	return q
}

func (q *PGQueue) partyStore() *party.Store {
	return party.NewStore(q.pool).WithPusher(q.partyEvents)
}

// recordFailures reports n tickets flipped to 'failed' for the given reason.
func (q *PGQueue) recordFailures(reason string, n int64) {
	if q.failures != nil && n > 0 {
		q.failures.MatchmakerTicketFailure(reason, int(n))
	}
}

// Enqueue persists a queued ticket. The caller must have a player
// authenticated context (tenant_id is read via RLS). A partial unique index
// enforces one active (queued) ticket per player per project; a second
// insert violates it and surfaces as a TicketActiveError carrying the id of
// the ticket already queued.
func (q *PGQueue) Enqueue(ctx context.Context, req EnqueueRequest) (*Ticket, error) {
	req.normalize()
	attrs := req.Attributes
	if len(attrs) == 0 {
		attrs = []byte("{}")
	}
	stringProps, err := marshalProps(req.StringProperties)
	if err != nil {
		return nil, fmt.Errorf("matchmaker: enqueue: %w", err)
	}
	numericProps, err := marshalProps(req.NumericProperties)
	if err != nil {
		return nil, fmt.Errorf("matchmaker: enqueue: %w", err)
	}
	var fleetID *int64
	if req.FleetID != 0 {
		fleetID = &req.FleetID
	}
	var expiresAt pgtype.Timestamptz
	if req.ExpiresAt != nil {
		expiresAt = pgtype.Timestamptz{Time: *req.ExpiresAt, Valid: true}
	}
	var ticket *Ticket
	var expiredStale int64
	err = q.pool.Q(ctx, func(tx pgx.Tx) error {
		gen := sqlcgen.New(tx)
		// Per-player concurrent-allocation cap: a fleet ticket that would push
		// the player past the cap of outstanding unclaimed allocations is
		// refused here. The count only sees committed matches, and the worker
		// inserts its match in a later transaction, so the advisory lock is
		// what serializes this check against that insert. Without it a ticket
		// enqueued while an earlier one is still allocating reads a stale
		// total and both commit.
		if req.Mode == ModeFleetAllocation && q.fleetCapsOn() {
			if lerr := gen.LockPlayerForFleetAllocation(ctx, req.PlayerID); lerr != nil {
				return lerr
			}
			if cerr := q.checkPlayerFleetCaps(ctx, gen, req.PlayerID); cerr != nil {
				return cerr
			}
		}
		// TTL-expire this player's stale queued ticket first: the one-active
		// unique index can't be time-aware, so an expired-but-unswept ticket
		// would otherwise trip the violation below and block re-queuing.
		n, xerr := gen.ExpirePlayerQueuedTicket(ctx, sqlcgen.ExpirePlayerQueuedTicketParams{
			ProjectID: req.ProjectID,
			PlayerID:  req.PlayerID,
		})
		if xerr != nil {
			return xerr
		}
		expiredStale = n
		row, qerr := gen.InsertMatchmakingTicket(ctx, sqlcgen.InsertMatchmakingTicketParams{
			ProjectID:         req.ProjectID,
			FleetID:           fleetID,
			PlayerID:          req.PlayerID,
			Region:            req.Region,
			GameMode:          req.GameMode,
			Attributes:        attrs,
			Mode:              string(req.Mode),
			MinCount:          int32(req.MinCount),      //nolint:gosec // bounded ≤ math.MaxInt32 by normalizeTicketCounts
			MaxCount:          int32(req.MaxCount),      //nolint:gosec // bounded ≤ math.MaxInt32 by normalizeTicketCounts
			CountMultiple:     int32(req.CountMultiple), //nolint:gosec // bounded ≤ math.MaxInt32 by normalizeTicketCounts
			AllowCrossRegion:  req.AllowCrossRegion,
			Query:             req.Query,
			StringProperties:  stringProps,
			NumericProperties: numericProps,
			ExpiresAt:         expiresAt,
		})
		if qerr != nil {
			return qerr
		}
		ticket = &Ticket{
			ID:                row.ID,
			EntryID:           row.EntryID,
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
			Status:            Status(row.Status),
			CreatedAt:         row.CreatedAt.Time,
			ExpiresAt:         req.ExpiresAt,
		}
		return nil
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Message == "party_member_must_leave" {
		return nil, ErrPartyMember
	}
	if webutil.IsUniqueViolation(err) {
		return nil, q.activeTicketError(ctx, req)
	}
	if err != nil {
		return nil, fmt.Errorf("matchmaker: enqueue: %w", err)
	}
	q.recordFailures(failureReasonExpired, expiredStale)
	q.notifyEnqueued(ctx, ticket)
	return ticket, nil
}

// notifyEnqueued wakes matchmaker workers for the ticket's bucket after the
// enqueue has committed. Replaces the per-row AFTER INSERT trigger that ran
// pg_notify inside the enqueue transaction (taking the cluster-global notify
// lock through the commit fsync). Debounced per enqueuing player — a bucket
// key would coalesce away the wakeup of a second player whose enqueue makes
// the group formable, deferring the match to the fallback tick. Loss is
// tolerated by that ticker, so send failures are logged and swallowed.
func (q *PGQueue) notifyEnqueued(ctx context.Context, t *Ticket) {
	var fleetID *int64
	if t.FleetID != 0 {
		f := t.FleetID
		fleetID = &f
	}
	payload, err := json.Marshal(ticketNotifyPayload{
		TenantID:  t.TenantID,
		ProjectID: t.ProjectID,
		Mode:      string(t.Mode),
		FleetID:   fleetID,
		Region:    t.Region,
		GameMode:  t.GameMode,
	})
	if err != nil {
		slog.WarnContext(ctx, "matchmaker: marshal notify payload", "err", err)
		return
	}
	// Project IDs are globally unique, so project+player identifies the
	// enqueuer without the tenant.
	key := fmt.Sprintf("%d:%d", t.ProjectID, t.PlayerID)
	if q.notify != nil && !q.notify.allow(key) {
		return
	}
	if err := q.pool.Notify(ctx, notifyChannel, string(payload)); err != nil {
		if q.notify != nil {
			q.notify.forget(key)
		}
		slog.WarnContext(ctx, "matchmaker: post-commit notify failed", "err", err)
	}
}

// activeTicketError builds the TicketActiveError for a rejected duplicate
// enqueue, looking up the id of the ticket already queued. The insert's
// transaction has been rolled back, so the lookup runs in its own query; if
// the active ticket can't be read back (a rare cancel race), the error is
// still a *TicketActiveError with a zero id so the handler maps it to a 409 —
// returning the bare sentinel would miss errors.As and degrade to a 500.
func (q *PGQueue) activeTicketError(ctx context.Context, req EnqueueRequest) error {
	var id int64
	lookupErr := q.pool.Q(ctx, func(tx pgx.Tx) error {
		var qerr error
		id, qerr = sqlcgen.New(tx).GetQueuedTicketForPlayer(ctx, sqlcgen.GetQueuedTicketForPlayerParams{
			ProjectID: req.ProjectID,
			PlayerID:  req.PlayerID,
		})
		return qerr
	})
	if lookupErr != nil {
		return &TicketActiveError{}
	}
	return &TicketActiveError{ActiveTicketID: id}
}

// marshalProps encodes a property map as JSONB, defaulting to {}.
func marshalProps[V any](m map[string]V) ([]byte, error) {
	if len(m) == 0 {
		return []byte("{}"), nil
	}
	return json.Marshal(m)
}

// unmarshalProps decodes a JSONB property column, tolerating empty input.
func unmarshalProps[V any](raw []byte) (map[string]V, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m map[string]V
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if len(m) == 0 {
		return nil, nil
	}
	return m, nil
}

// Get returns the ticket if it belongs to the tenant on ctx; otherwise
// ErrNotFound.
func (q *PGQueue) Get(ctx context.Context, id, playerID int64) (*Ticket, error) {
	var t *Ticket
	err := q.pool.Q(ctx, func(tx pgx.Tx) error {
		row, qerr := sqlcgen.New(tx).GetMatchmakingTicket(ctx, sqlcgen.GetMatchmakingTicketParams{
			ID:       id,
			PlayerID: playerID,
		})
		if qerr != nil {
			if errors.Is(qerr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return qerr
		}
		stringProps, perr := unmarshalProps[string](row.StringProperties)
		if perr != nil {
			return perr
		}
		numericProps, perr := unmarshalProps[float64](row.NumericProperties)
		if perr != nil {
			return perr
		}
		t = &Ticket{
			ID:                row.ID,
			EntryID:           row.EntryID,
			PartyID:           derefFleetID(row.PartyID),
			TenantID:          row.TenantID,
			ProjectID:         row.ProjectID,
			FleetID:           derefFleetID(row.FleetID),
			PlayerID:          row.PlayerID,
			Mode:              Mode(row.Mode),
			Region:            row.Region,
			GameMode:          row.GameMode,
			Attributes:        row.Attributes,
			MinCount:          int(row.MinCount),
			MaxCount:          int(row.MaxCount),
			CountMultiple:     int(row.CountMultiple),
			AllowCrossRegion:  row.AllowCrossRegion,
			Query:             row.Query,
			StringProperties:  stringProps,
			NumericProperties: numericProps,
			Status:            Status(row.Status),
			MatchID:           row.MatchID,
			MatchAddress:      row.MatchAddress,
			MatchProtocol:     row.MatchProtocol,
			FailureReason:     derefString(row.FailureReason),
			CreatedAt:         row.CreatedAt.Time,
		}
		if row.MatchedAt.Valid {
			v := row.MatchedAt.Time
			t.MatchedAt = &v
		}
		if row.ExpiresAt.Valid {
			v := row.ExpiresAt.Time
			t.ExpiresAt = &v
		}
		return nil
	})
	return t, err
}

func derefFleetID(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// Cancel sets a queued ticket to cancelled and clears any active claim.
// Returns ErrAlreadyTerminal when the ticket is past 'queued'.
func (q *PGQueue) Cancel(ctx context.Context, id, playerID int64) error {
	return q.pool.Q(ctx, func(tx pgx.Tx) error {
		var partyID *int64
		if err := tx.QueryRow(ctx, `SELECT party_id FROM matchmaking_tickets WHERE id=$1 AND player_id=$2`, id, playerID).Scan(&partyID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if partyID != nil {
			return ErrPartyTicket
		}
		if err := lockPartyEntries(ctx, tx, []int64{id}); err != nil {
			return err
		}
		arg := sqlcgen.CancelMatchmakingTicketParams{
			ID:       id,
			PlayerID: playerID,
		}
		_, qerr := sqlcgen.New(tx).CancelMatchmakingTicket(ctx, arg)
		if errors.Is(qerr, pgx.ErrNoRows) {
			row, gerr := sqlcgen.New(tx).GetMatchmakingTicket(ctx, sqlcgen.GetMatchmakingTicketParams(arg))
			if errors.Is(gerr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if gerr != nil {
				return gerr
			}
			if Status(row.Status) != StatusQueued {
				return ErrAlreadyTerminal
			}
			return ErrNotFound
		}
		if qerr != nil {
			return qerr
		}
		// A party ticket was refused above, so no party changes here.
		_, err := settleEntries(ctx, tx, []int64{id}, "")
		return err
	})
}

// ListReadyBuckets is privileged: it scans across all tenants for buckets
// holding unclaimed queued tickets.
func (q *PGQueue) ListReadyBuckets(ctx context.Context) ([]Bucket, error) {
	if err := q.partyStore().Sweep(ctx); err != nil {
		slog.ErrorContext(ctx, "party sweep failed", "error", err)
	}
	var out []Bucket
	err := q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, qerr := sqlcgen.New(tx).ListReadyMatchmakerBuckets(ctx)
		if qerr != nil {
			return qerr
		}
		for _, r := range rows {
			out = append(out, Bucket{
				TenantID:  r.TenantID,
				ProjectID: r.ProjectID,
				Mode:      Mode(r.Mode),
				FleetID:   derefFleetID(r.FleetID),
				Region:    r.Region,
				GameMode:  r.GameMode,
			})
		}
		return nil
	})
	return out, err
}

// ClaimBucket stakes a UUID-keyed claim on up to max unclaimed queued
// tickets, oldest first. Status stays 'queued'; only claim_id / claimed_at /
// claim_expires_at are set. Returns nil when nothing was claimable.
func (q *PGQueue) ClaimBucket(ctx context.Context, bucket Bucket, max int, ttl time.Duration, only ...int64) (*Claim, error) {
	claimUUID, err := uuid.NewRandom()
	if err != nil {
		return nil, fmt.Errorf("matchmaker: generate claim uuid: %w", err)
	}
	pgUUID := pgtype.UUID{Bytes: claimUUID, Valid: true}
	pgTTL := pgtype.Interval{Microseconds: ttl.Microseconds(), Valid: true}

	var rows []sqlcgen.ClaimMatchmakerBucketRow
	err = q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		r, qerr := sqlcgen.New(tx).ClaimMatchmakerBucket(ctx, sqlcgen.ClaimMatchmakerBucketParams{
			TenantID:  bucket.TenantID,
			ProjectID: bucket.ProjectID,
			Mode:      string(bucket.Mode),
			FleetID:   bucket.fleetRef(),
			Region:    bucket.Region,
			GameMode:  bucket.GameMode,
			TicketIds: only,
			ClaimID:   pgUUID,
			Ttl:       pgTTL,
			Limit:     int32(max), //nolint:gosec // worker batch cap, small constant
		})
		if qerr != nil {
			return qerr
		}
		rows = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		// Another worker won the race; the next tick or notify retries.
		return nil, nil
	}
	tickets, err := decodeTickets(rows)
	if err != nil {
		return nil, err
	}
	claim := &Claim{ID: claimUUID.String(), Tickets: tickets}
	claim.Tickets, err = q.cancelBlocked(db.WithTenant(ctx, bucket.TenantID), tickets)
	if err != nil {
		// No player did anything wrong, so the claim costs no attempt.
		settleCtx, cancel := settleContext(ctx)
		defer cancel()
		return nil, errors.Join(err, q.ReturnUnmatched(settleCtx, claim))
	}
	return claim, nil
}

// ListWaiting returns the oldest waiting tickets of the bucket. It drops the
// last entry of a full list, which can have more tickets behind the limit.
func (q *PGQueue) ListWaiting(ctx context.Context, bucket Bucket, max int) ([]*Ticket, error) {
	var rows []sqlcgen.ClaimMatchmakerBucketRow
	err := q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		found, err := sqlcgen.New(tx).ListWaitingMatchmakerTickets(ctx, sqlcgen.ListWaitingMatchmakerTicketsParams{
			TenantID:  bucket.TenantID,
			ProjectID: bucket.ProjectID,
			Mode:      string(bucket.Mode),
			FleetID:   bucket.fleetRef(),
			Region:    bucket.Region,
			GameMode:  bucket.GameMode,
			Limit:     int32(max), //nolint:gosec // small constant of the worker
		})
		for _, r := range found {
			rows = append(rows, sqlcgen.ClaimMatchmakerBucketRow(r))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	tickets, err := decodeTickets(rows)
	if err != nil || len(tickets) < max {
		return tickets, err
	}
	last := tickets[len(tickets)-1].EntryID
	return slices.DeleteFunc(tickets, func(t *Ticket) bool { return t.EntryID == last }), nil
}

// fleetRef is the fleet of the bucket as a query argument: nil for no fleet.
func (b Bucket) fleetRef() *int64 {
	if b.FleetID == 0 {
		return nil
	}
	return &b.FleetID
}

func decodeTickets(rows []sqlcgen.ClaimMatchmakerBucketRow) ([]*Ticket, error) {
	tickets := make([]*Ticket, 0, len(rows))
	for _, r := range rows {
		stringProps, perr := unmarshalProps[string](r.StringProperties)
		if perr != nil {
			return nil, perr
		}
		numericProps, perr := unmarshalProps[float64](r.NumericProperties)
		if perr != nil {
			return nil, perr
		}
		tickets = append(tickets, &Ticket{
			ID:      r.ID,
			EntryID: r.EntryID, PartyID: derefFleetID(r.PartyID),
			TenantID:          r.TenantID,
			ProjectID:         r.ProjectID,
			FleetID:           derefFleetID(r.FleetID),
			PlayerID:          r.PlayerID,
			Mode:              Mode(r.Mode),
			Region:            r.Region,
			GameMode:          r.GameMode,
			Attributes:        r.Attributes,
			MinCount:          int(r.MinCount),
			MaxCount:          int(r.MaxCount),
			CountMultiple:     int(r.CountMultiple),
			AllowCrossRegion:  r.AllowCrossRegion,
			Query:             r.Query,
			StringProperties:  stringProps,
			NumericProperties: numericProps,
			Status:            Status(r.Status),
			MatchAddress:      r.MatchAddress,
			MatchProtocol:     r.MatchProtocol,
			CreatedAt:         r.CreatedAt.Time,
		})
	}
	return tickets, nil
}

// cancelBlocked cancels the entries of players who may not play any more, for
// example after a ban, and returns the other tickets.
func (q *PGQueue) cancelBlocked(ctx context.Context, tickets []*Ticket) ([]*Ticket, error) {
	var blocked []int64
	var changes []party.Change
	err := q.pool.Q(ctx, func(tx pgx.Tx) error {
		gen := sqlcgen.New(tx)
		var err error
		blocked, err = gen.ListBlockedMatchmakerTickets(ctx, ticketIDs(tickets))
		if err != nil || len(blocked) == 0 {
			return err
		}
		if err := lockPartyEntries(ctx, tx, blocked); err != nil {
			return err
		}
		if err := gen.CancelMatchmakerTickets(ctx, blocked); err != nil {
			return err
		}
		changes, err = settleEntries(ctx, tx, blocked, "")
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("matchmaker: cancel tickets of blocked players: %w", err)
	}
	if len(blocked) == 0 {
		return tickets, nil
	}
	party.PushChanges(ctx, q.partyEvents, changes)
	entries := make(map[int64]bool, len(blocked))
	for _, t := range tickets {
		if slices.Contains(blocked, t.ID) {
			entries[t.EntryID] = true
		}
	}
	return slices.DeleteFunc(tickets, func(t *Ticket) bool { return entries[t.EntryID] }), nil
}

// CommitTickets flips the given still-queued claim tickets to 'matched' with
// the given match id, address and protocol hint, all-or-none. A full commit
// returns (len, nil); a fully drifted claim returns (0, nil); a partial
// commit rolls the flip back and returns the would-be count with
// ErrShortCommit.
func (q *PGQueue) CommitTickets(ctx context.Context, claim *Claim, ticketIDs []int64, matchID, matchAddress, matchProtocol string) (int64, error) {
	if claim == nil || claim.ID == "" || len(ticketIDs) == 0 {
		return 0, nil
	}
	pgUUID, err := parseClaimID(claim.ID)
	if err != nil {
		return 0, err
	}
	var n int64
	var changes []party.Change
	err = q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var err error
		n, changes, err = commitTicketsTx(ctx, tx, pgUUID, ticketIDs, matchID, matchAddress, matchProtocol)
		return err
	})
	if errors.Is(err, ErrShortCommit) {
		return n, ErrShortCommit
	}
	if err == nil {
		party.PushChanges(ctx, q.partyEvents, changes)
	}
	return n, err
}

// ReturnTickets un-claims the given still-queued claim tickets without
// penalty (short-commit survivors go back to waiting).
func (q *PGQueue) ReturnTickets(ctx context.Context, claim *Claim, ticketIDs []int64) error {
	if claim == nil || claim.ID == "" || len(ticketIDs) == 0 {
		return nil
	}
	pgUUID, err := parseClaimID(claim.ID)
	if err != nil {
		return err
	}
	return q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		if err := lockPartyEntries(ctx, tx, ticketIDs); err != nil {
			return err
		}
		if err := requireWholeEntries(ctx, tx, ticketIDs); err != nil {
			return err
		}
		_, qerr := sqlcgen.New(tx).ReturnMatchmakerTicketsByID(ctx, sqlcgen.ReturnMatchmakerTicketsByIDParams{
			ClaimID:   pgUUID,
			TicketIds: ticketIDs,
		})
		return qerr
	})
}

// ReleaseTickets clears the claim on the given tickets, bumps
// allocation_attempts, and flips to 'failed' on the Nth attempt.
func (q *PGQueue) ReleaseTickets(ctx context.Context, claim *Claim, ticketIDs []int64, maxAttempts int) error {
	if claim == nil || claim.ID == "" || len(ticketIDs) == 0 {
		return nil
	}
	pgUUID, err := parseClaimID(claim.ID)
	if err != nil {
		return err
	}
	var failed int64
	var changes []party.Change
	err = q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		if err := lockPartyEntries(ctx, tx, ticketIDs); err != nil {
			return err
		}
		if err := requireWholeEntries(ctx, tx, ticketIDs); err != nil {
			return err
		}
		var qerr error
		failed, qerr = sqlcgen.New(tx).ReleaseMatchmakerTickets(ctx, sqlcgen.ReleaseMatchmakerTicketsParams{
			MaxAttempts: int32(maxAttempts), //nolint:gosec // operator config (MaxAttempts), validated > 0 by NewWorker
			ClaimID:     pgUUID,
			TicketIds:   ticketIDs,
		})
		if qerr != nil {
			return qerr
		}
		changes, qerr = settleEntries(ctx, tx, ticketIDs, "")
		return qerr
	})
	if err != nil {
		return err
	}
	party.PushChanges(ctx, q.partyEvents, changes)
	q.recordFailures(failureReasonAttemptsExhausted, failed)
	return nil
}

// ReturnUnmatched un-claims whatever the claim still holds without touching
// allocation_attempts.
func (q *PGQueue) ReturnUnmatched(ctx context.Context, claim *Claim) error {
	if claim == nil || claim.ID == "" {
		return nil
	}
	pgUUID, err := parseClaimID(claim.ID)
	if err != nil {
		return err
	}
	return q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		gen := sqlcgen.New(tx)
		if qerr := gen.LockMatchmakerClaimEntries(ctx, pgUUID); qerr != nil {
			return qerr
		}
		_, qerr := gen.ReturnMatchmakerClaim(ctx, pgUUID)
		return qerr
	})
}

// SweepStaleClaims releases every claim whose lease has expired and fails
// unclaimed tickets past their TTL. The released count feeds the worker's
// housekeeping log; the per-reason failure breakdown feeds the failure
// counter (attempts_exhausted from the cap, expired from the TTL sweep).
func (q *PGQueue) SweepStaleClaims(ctx context.Context, maxAttempts int) (int64, error) {
	var n, attemptsFailed, expired int64
	var changes []party.Change
	err := q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		if err := lockPartyEntries(ctx, tx, nil); err != nil {
			return err
		}
		gen := sqlcgen.New(tx)
		swept, qerr := gen.SweepStaleMatchmakerClaims(ctx, int32(maxAttempts)) //nolint:gosec // operator config (MaxAttempts), validated > 0 by NewWorker
		if qerr != nil {
			return qerr
		}
		attemptsFailed = swept.Failed
		expired, qerr = gen.ExpireMatchmakerTickets(ctx)
		n = swept.Released + expired
		if qerr != nil {
			return qerr
		}
		changes, qerr = settleEntries(ctx, tx, nil, "")
		return qerr
	})
	if err != nil {
		return 0, err
	}
	party.PushChanges(ctx, q.partyEvents, changes)
	q.recordFailures(failureReasonAttemptsExhausted, attemptsFailed)
	q.recordFailures(failureReasonExpired, expired)
	return n, nil
}

// QueueStats returns a cross-tenant sample of queue depth and oldest-ticket
// age per (mode, region) bucket for the observability gauges. Privileged: runs
// over the bootstrap role, like the sweeper.
func (q *PGQueue) QueueStats(ctx context.Context) ([]BucketStat, error) {
	var out []BucketStat
	err := q.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, qerr := sqlcgen.New(tx).MatchmakerQueueStats(ctx)
		if qerr != nil {
			return qerr
		}
		out = make([]BucketStat, 0, len(rows))
		for _, r := range rows {
			out = append(out, BucketStat{
				Mode:             r.Mode,
				Region:           r.Region,
				Depth:            r.Depth,
				OldestAgeSeconds: r.OldestAgeSeconds,
			})
		}
		return nil
	})
	return out, err
}

// CreateMatch persists a committed match result under the tenant on ctx.
func (q *PGQueue) CreateMatch(ctx context.Context, m *Match) error {
	return q.pool.Q(ctx, func(tx pgx.Tx) error { return q.createMatchTx(ctx, tx, m) })
}

func (q *PGQueue) createMatchTx(ctx context.Context, tx pgx.Tx, m *Match) error {
	gen := sqlcgen.New(tx)
	if err := q.reserveFleetCap(ctx, gen, m); err != nil {
		return err
	}
	return insertMatch(ctx, gen, m)
}

func insertMatch(ctx context.Context, gen *sqlcgen.Queries, m *Match) error {
	roster, err := json.Marshal(m.Roster)
	if err != nil {
		return fmt.Errorf("matchmaker: marshal roster: %w", err)
	}
	var fleetID *int64
	if m.FleetID != 0 {
		f := m.FleetID
		fleetID = &f
	}
	var allocationID *int64
	if m.AllocationID != 0 {
		id := int64(m.AllocationID)
		allocationID = &id
	}
	var hostPlayerID *int64
	if m.HostPlayerID != 0 {
		h := m.HostPlayerID
		hostPlayerID = &h
	}
	claimedAt := pgtype.Timestamptz{}
	if !m.ClaimedAt.IsZero() {
		claimedAt = pgtype.Timestamptz{Time: m.ClaimedAt, Valid: true}
	}

	return gen.InsertMatchmakerMatch(ctx, sqlcgen.InsertMatchmakerMatchParams{
		ID:           m.ID,
		ProjectID:    m.ProjectID,
		Mode:         string(m.Mode),
		FleetID:      fleetID,
		Address:      m.Address,
		Protocol:     m.Protocol,
		SessionID:    m.SessionID,
		JoinCode:     m.JoinCode,
		AllocationID: allocationID,
		ClaimedAt:    claimedAt,
		Roster:       roster,
		ExpiresAt:    pgtype.Timestamptz{Time: m.ExpiresAt, Valid: true},
		HostPlayerID: hostPlayerID,
	})
}

// reserveFleetCap re-checks the per-player unclaimed-allocation cap inside the
// insert transaction. Enqueue already checked it, but that ran before the
// backend allocation and in its own transaction, so a ticket enqueued during
// an in-flight allocation could read a stale total. Locking each roster player
// here serializes against that check. Players are locked in id order so two
// workers sharing a roster cannot deadlock.
func (q *PGQueue) reserveFleetCap(ctx context.Context, gen *sqlcgen.Queries, m *Match) error {
	if m.Mode != ModeFleetAllocation || !q.fleetCapsOn() {
		return nil
	}
	ids := make([]int64, 0, len(m.Roster))
	for _, r := range m.Roster {
		ids = append(ids, r.PlayerID)
	}
	slices.Sort(ids)
	for _, playerID := range slices.Compact(ids) {
		if err := gen.LockPlayerForFleetAllocation(ctx, playerID); err != nil {
			return err
		}
		if err := q.checkPlayerFleetCaps(ctx, gen, playerID); err != nil {
			return err
		}
	}
	return nil
}

// ticketsWithMembers joins each ticket to its party member row, and
// partyMemberAbsent matches a party ticket whose player left the party or
// passed the disconnect deadline. The commit refuses such a group.
const (
	ticketsWithMembers = `matchmaking_tickets t
 LEFT JOIN party_members m ON m.party_id=t.party_id AND m.player_id=t.player_id`
	partyMemberAbsent = `t.party_id IS NOT NULL AND (m.player_id IS NULL OR m.disconnect_deadline<=clock_timestamp())`
)

// RecordAbortedFleetStart keeps a server start whose tickets never committed
// visible to the hourly cap. It stores the match as claimed: a claimed row
// does not count for the unclaimed cap, and the GC does not deallocate it.
// The roster holds the players who made the commit fail (ticket left the
// claim, or absent from the party), so the others are not charged. With no
// such player (the claim lease ran out) the whole group is charged.
func (q *PGQueue) RecordAbortedFleetStart(ctx context.Context, claim *Claim, ids []int64, m *Match) error {
	if q.maxFleetAllocsPerHour <= 0 {
		return nil
	}
	claimID, err := parseClaimID(claim.ID)
	if err != nil {
		return err
	}
	return q.pool.Q(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT t.player_id FROM `+ticketsWithMembers+`
 WHERE t.id=ANY($1::bigint[]) AND (`+partyMemberAbsent+`
  OR NOT (t.status='queued' AND t.claim_id IS NOT DISTINCT FROM $2
   AND (t.expires_at IS NULL OR t.expires_at>now())))`, ids, claimID)
		if err != nil {
			return err
		}
		cause, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		aborted := *m
		aborted.ClaimedAt = time.Now()
		if len(cause) > 0 {
			aborted.Roster = nil
			for _, r := range m.Roster {
				if slices.Contains(cause, r.PlayerID) {
					aborted.Roster = append(aborted.Roster, r)
				}
			}
		}
		return insertMatch(ctx, sqlcgen.New(tx), &aborted)
	})
}

// DeleteUnclaimedMatch drops an unclaimed match whose tickets never committed.
func (q *PGQueue) DeleteUnclaimedMatch(ctx context.Context, id string) error {
	return q.pool.Q(ctx, func(tx pgx.Tx) error {
		_, err := sqlcgen.New(tx).DeleteUnclaimedMatchmakerMatch(ctx, id)
		return err
	})
}

// GetMatch returns the match by id for the tenant on ctx.
func (q *PGQueue) GetMatch(ctx context.Context, id string) (*Match, error) {
	var m *Match
	err := q.pool.Q(ctx, func(tx pgx.Tx) error {
		row, qerr := sqlcgen.New(tx).GetMatchmakerMatch(ctx, id)
		if errors.Is(qerr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qerr != nil {
			return qerr
		}
		m, qerr = decodeMatchmakerMatch(row)
		return qerr
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// ClaimMatch atomically claims and returns an unexpired match for polling or
// successful realtime delivery.
func (q *PGQueue) ClaimMatch(ctx context.Context, id string) (*Match, error) {
	var m *Match
	err := q.pool.Q(ctx, func(tx pgx.Tx) error {
		row, qerr := sqlcgen.New(tx).ClaimMatchmakerMatch(ctx, id)
		if errors.Is(qerr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if qerr != nil {
			return qerr
		}
		m, qerr = decodeMatchmakerMatch(row)
		return qerr
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

func decodeMatchmakerMatch(row sqlcgen.MatchmakerMatch) (*Match, error) {
	var roster []RosterEntry
	if err := json.Unmarshal(row.Roster, &roster); err != nil {
		return nil, fmt.Errorf("matchmaker: unmarshal roster: %w", err)
	}
	return &Match{
		ID:           row.ID,
		TenantID:     row.TenantID,
		ProjectID:    row.ProjectID,
		Mode:         Mode(row.Mode),
		FleetID:      derefFleetID(row.FleetID),
		Address:      row.Address,
		Protocol:     row.Protocol,
		SessionID:    row.SessionID,
		JoinCode:     row.JoinCode,
		HostPlayerID: derefFleetID(row.HostPlayerID),
		AllocationID: fleet.AllocationID(derefFleetID(row.AllocationID)),
		ClaimedAt:    row.ClaimedAt.Time,
		Roster:       roster,
		CreatedAt:    row.CreatedAt.Time,
		ExpiresAt:    row.ExpiresAt.Time,
	}, nil
}

// Listen subscribes to the matchmaker_ticket NOTIFY channel and dispatches
// each bucket payload to fn. Returns nil on ctx.Done() and a wrapped error
// if the underlying connection drops — the worker reconnects with backoff
// and the fallback ticker covers any gap.
func (q *PGQueue) Listen(ctx context.Context, fn func(Bucket)) error {
	return q.pool.ListenChannel(ctx, notifyChannel, func(payload string) {
		var p struct {
			TenantID  int64  `json:"tenant_id"`
			ProjectID int64  `json:"project_id"`
			Mode      string `json:"mode"`
			FleetID   *int64 `json:"fleet_id"`
			Region    string `json:"region"`
			GameMode  string `json:"game_mode"`
		}
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			slog.WarnContext(ctx, "matchmaker: malformed notify payload", "err", err, "payload", payload)
			return
		}
		// Region is a bucket dimension only for fleet_allocation — blank
		// it for other modes so notify buckets match ListReadyBuckets.
		region := p.Region
		if Mode(p.Mode) != ModeFleetAllocation {
			region = ""
		}
		fn(Bucket{TenantID: p.TenantID, ProjectID: p.ProjectID, Mode: Mode(p.Mode), FleetID: derefFleetID(p.FleetID), Region: region, GameMode: p.GameMode})
	})
}

func parseClaimID(s string) (pgtype.UUID, error) {
	u, err := uuid.Parse(s)
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("matchmaker: parse claim id %q: %w", s, err)
	}
	return pgtype.UUID{Bytes: u, Valid: true}, nil
}

func commitTicketsTx(ctx context.Context, tx pgx.Tx, claimID pgtype.UUID, ids []int64, matchID, address, protocol string) (int64, []party.Change, error) {
	if err := lockPartyEntries(ctx, tx, ids); err != nil {
		return 0, nil, err
	}
	if err := requireWholeEntries(ctx, tx, ids); err != nil {
		return 0, nil, err
	}
	// The presence sweep may not have run since the backend call began.
	// Check deadlines under the party lock before committing its snapshot.
	var disconnected bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+ticketsWithMembers+`
 WHERE t.id=ANY($1::bigint[]) AND t.status='queued' AND `+partyMemberAbsent+`)`, ids).Scan(&disconnected)
	if err != nil {
		return 0, nil, err
	}
	if disconnected {
		return 0, nil, ErrShortCommit
	}
	// A ban can arrive while the backend starts a server. The next claim
	// cancels the ticket.
	blocked, err := sqlcgen.New(tx).ListBlockedMatchmakerTickets(ctx, ids)
	if err != nil {
		return 0, nil, err
	}
	if len(blocked) > 0 {
		return 0, nil, ErrShortCommit
	}
	n, err := sqlcgen.New(tx).CommitMatchmakerTickets(ctx, sqlcgen.CommitMatchmakerTicketsParams{MatchID: matchID, MatchAddress: address, MatchProtocol: protocol, ClaimID: claimID, TicketIds: ids})
	if err != nil {
		return n, nil, err
	}
	if n == 0 {
		return 0, nil, nil
	}
	if n != int64(len(ids)) {
		return n, nil, ErrShortCommit
	}
	changes, err := settleEntries(ctx, tx, ids, matchID)
	return n, changes, err
}

// CommitMatch persists the result and settles every entry in one transaction.
func (q *PGQueue) CommitMatch(ctx context.Context, claim *Claim, ids []int64, m *Match) (int64, error) {
	if claim == nil || len(ids) == 0 {
		return 0, nil
	}
	claimID, err := parseClaimID(claim.ID)
	if err != nil {
		return 0, err
	}
	var n int64
	var changes []party.Change
	drift := errors.New("claim drifted")
	err = q.pool.Q(ctx, func(tx pgx.Tx) error {
		if err := lockPartyEntries(ctx, tx, ids); err != nil {
			return err
		}
		if err := q.createMatchTx(ctx, tx, m); err != nil {
			return err
		}
		var err error
		n, changes, err = commitTicketsTx(ctx, tx, claimID, ids, m.ID, m.Address, m.Protocol)
		if err != nil {
			return err
		}
		if n == 0 {
			return drift
		}
		_, err = tx.Exec(ctx, `DELETE FROM matchmaking_resolutions WHERE id=$1`, m.ID)
		return err
	})
	if errors.Is(err, drift) {
		return 0, nil
	}
	if err == nil {
		party.PushChanges(ctx, q.partyEvents, changes)
	}
	return n, err
}

// EndResolution drops the row of BeginResolution when no server start left an
// allocation row. With such a row, the cleanup job still needs it.
func (q *PGQueue) EndResolution(ctx context.Context, m *Match) error {
	return q.pool.Q(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM matchmaking_resolutions r WHERE id=$1
			AND NOT EXISTS(SELECT 1 FROM game_server_allocations a WHERE a.metadata->>'ggscale.dev/resolution-id'=r.id)`, m.ID)
		return err
	})
}

// BeginResolution makes backend work discoverable if the worker crashes before
// the match transaction. Allocations carry this ID in their persisted labels.
func (q *PGQueue) BeginResolution(ctx context.Context, m *Match) error {
	return q.pool.Q(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO matchmaking_resolutions(id,tenant_id,project_id,expires_at) VALUES($1,$2,$3,$4)`, m.ID, m.TenantID, m.ProjectID, m.ExpiresAt)
		return err
	})
}

// MatchOf returns the match id of a ticket, "" when it has none.
func (q *PGQueue) MatchOf(ctx context.Context, ticketID int64) (string, error) {
	var matchID string
	err := q.pool.Q(ctx, func(tx pgx.Tx) (err error) {
		matchID, err = sqlcgen.New(tx).LockTicketMatchID(ctx, ticketID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return matchID, err
}
