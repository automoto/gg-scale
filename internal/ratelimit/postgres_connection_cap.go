package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/automoto/gg-scale/internal/cache"
	"github.com/automoto/gg-scale/internal/db"
)

type postgresGrantStore struct {
	pool *db.Pool
}

func newPostgresGrantStore(pool *db.Pool) *postgresGrantStore {
	return &postgresGrantStore{pool: pool}
}

// NewPostgresConnectionCap creates one process-owned regional capacity
// manager. The holder ID includes a boot UUID so overlapping Dokku generations
// on the same host never share a lease. storeTimeout limits one database call
// of a connection.
func NewPostgresConnectionCap(pool *db.Pool, region string, reg prometheus.Registerer, storeTimeout time.Duration) *LeasedConnectionCap {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "unknown"
	}
	return newLeasedConnectionCap(newPostgresGrantStore(pool), reg, leasedCapOptions{
		Region:        region,
		HolderID:      hostname + "/" + uuid.NewString(),
		Lease:         defaultGrantLease,
		RenewInterval: defaultRenewInterval,

		OperationTimeout: storeTimeout,
	})
}

func (s *postgresGrantStore) Sync(ctx context.Context, req grantRequest) (grantResult, error) {
	if req.TenantID <= 0 {
		return grantResult{}, fmt.Errorf("tenant ID must be positive")
	}
	if req.Region == "" || req.HolderID == "" {
		return grantResult{}, fmt.Errorf("region and holder ID are required")
	}
	if req.Caps.Sustained <= 0 || req.Caps.Ceiling < req.Caps.Sustained {
		return grantResult{}, fmt.Errorf("invalid connection caps: sustained=%d ceiling=%d", req.Caps.Sustained, req.Caps.Ceiling)
	}
	if req.Used < 0 || req.Requested < 0 || req.Lease <= 0 {
		return grantResult{}, fmt.Errorf("invalid grant request")
	}

	var result grantResult
	tenantCtx := db.WithTenant(ctx, req.TenantID)
	err := s.pool.Q(tenantCtx, func(tx pgx.Tx) error {
		read := &pgx.Batch{}
		read.Queue(`
INSERT INTO realtime_connection_cap_states (
    tenant_id, region, sustained, ceiling, burst_remaining_ns, last_assessed_at
) VALUES ($1, $2, $3, $4, $5, transaction_timestamp())
ON CONFLICT (tenant_id, region) DO NOTHING`,
			req.TenantID, req.Region, req.Caps.Sustained, req.Caps.Ceiling, int64(ConnectionBurstBudget))
		states, now, err := lockCapStates(tenantCtx, tx, read, req.Region, []int64{req.TenantID})
		if err != nil {
			return err
		}
		state := states[req.TenantID]
		if state == nil {
			return fmt.Errorf("connection grant state is missing")
		}
		state.charge(now)
		state.burst.Sustained = req.Caps.Sustained

		var totalUsed, otherAllocated, otherUsed int64
		for _, grant := range state.grants {
			totalUsed += grant.used
			if grant.holderID == req.HolderID {
				continue
			}
			otherAllocated += grant.allocated
			otherUsed += grant.used
		}
		limit := req.Caps.Ceiling
		reason := CapRejectCeiling
		if req.Caps.Ceiling > req.Caps.Sustained && state.burst.BurstRemaining <= 0 {
			limit = req.Caps.Sustained
			reason = CapRejectBudget
		}
		// Established sockets are never dropped to repair an expired or stale
		// grant. Preserve their count and stop issuing new permits until the
		// regional total returns below the configured wall.
		allocated := max(req.Used, min(req.Used+req.Requested, max(0, limit-otherAllocated)))

		write := &pgx.Batch{}
		queuePruneGrants(write, req.TenantID, req.Region, now)
		if allocated > 0 {
			write.Queue(`
INSERT INTO realtime_connection_grants (
    tenant_id, region, holder_id, allocated, used, expires_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (tenant_id, region, holder_id) DO UPDATE SET
    allocated = EXCLUDED.allocated,
    used = EXCLUDED.used,
    expires_at = EXCLUDED.expires_at,
    updated_at = EXCLUDED.updated_at`,
				req.TenantID, req.Region, req.HolderID, allocated, req.Used, now.Add(req.Lease), now)
		}
		write.Queue(`
UPDATE realtime_connection_cap_states
SET sustained = $3,
    ceiling = $4,
    burst_remaining_ns = $5,
    last_assessed_at = $6,
    updated_at = $6
WHERE tenant_id = $1 AND region = $2`,
			req.TenantID, req.Region, req.Caps.Sustained, req.Caps.Ceiling,
			int64(state.burst.BurstRemaining), state.burst.LastAssessed)
		if err := tx.SendBatch(tenantCtx, write).Close(); err != nil {
			return fmt.Errorf("connection grant write: %w", err)
		}

		result = grantResult{Allocated: allocated, Current: otherUsed + req.Used}
		if allocated <= req.Used {
			result.Reason = reason
		}
		return nil
	})
	if err != nil {
		return grantResult{}, err
	}
	return result, nil
}

func (s *postgresGrantStore) Release(ctx context.Context, req grantRelease) error {
	if req.TenantID <= 0 || req.Region == "" || req.HolderID == "" {
		return fmt.Errorf("invalid connection grant release")
	}
	return s.chargeAndPrune(ctx, req.TenantID, req.Region, func(write *pgx.Batch) {
		write.Queue(`
DELETE FROM realtime_connection_grants
WHERE tenant_id = $1 AND region = $2 AND holder_id = $3`,
			req.TenantID, req.Region, req.HolderID)
	})
}

// chargeAndPrune charges the burst time of a tenant up to now, then deletes
// its expired grants. more adds writes to the same transaction.
func (s *postgresGrantStore) chargeAndPrune(ctx context.Context, tenantID int64, region string, more func(*pgx.Batch)) error {
	tenantCtx := db.WithTenant(ctx, tenantID)
	return s.pool.Q(tenantCtx, func(tx pgx.Tx) error {
		states, now, err := lockCapStates(tenantCtx, tx, &pgx.Batch{}, region, []int64{tenantID})
		if err != nil {
			return err
		}
		if len(states) == 0 {
			return nil
		}
		for _, state := range states {
			state.charge(now)
		}
		write := &pgx.Batch{}
		queueCharges(write, region, states)
		queuePruneGrants(write, tenantID, region, now)
		if more != nil {
			more(write)
		}
		if err := tx.SendBatch(tenantCtx, write).Close(); err != nil {
			return fmt.Errorf("connection grant release: %w", err)
		}
		return nil
	})
}

// SweepExpiredConnectionGrants removes the grants of processes that ended
// without a release. It charges their use first: a crash must not give a
// tenant its burst time back. It returns the number of tenant regions swept.
func SweepExpiredConnectionGrants(ctx context.Context, pool *db.Pool) (int, error) {
	type key struct {
		TenantID int64
		Region   string
	}
	var expired []key
	err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
SELECT DISTINCT tenant_id, region
FROM realtime_connection_grants
WHERE expires_at <= transaction_timestamp()`)
		if err != nil {
			return err
		}
		expired, err = pgx.CollectRows(rows, pgx.RowToStructByPos[key])
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("list expired connection grants: %w", err)
	}
	store := newPostgresGrantStore(pool)
	swept := 0
	var errs []error
	for _, k := range expired {
		if err := store.chargeAndPrune(ctx, k.TenantID, k.Region, nil); err != nil {
			errs = append(errs, fmt.Errorf("tenant %d: %w", k.TenantID, err))
			continue
		}
		swept++
	}
	return swept, errors.Join(errs...)
}

type capGrant struct {
	holderID  string
	allocated int64
	used      int64
	expiresAt time.Time
}

// capState is the locked state row of one tenant with its grants, the grant
// that expires first in front.
type capState struct {
	burst  cache.BurstSlotState
	grants []capGrant
}

// charge accounts for the burst time up to now with the counts that were in
// the store during that time, and drops the expired grants. The use of an
// expired grant counts until its end.
func (s *capState) charge(now time.Time) {
	var used int64
	for _, grant := range s.grants {
		used += grant.used
	}
	expired := 0
	for _, grant := range s.grants {
		if grant.expiresAt.After(now) {
			break
		}
		s.burst.Count = used
		cache.AssessBurst(&s.burst, grant.expiresAt)
		used -= grant.used
		expired++
	}
	s.grants = s.grants[expired:]
	s.burst.Count = used
	cache.AssessBurst(&s.burst, now)
}

// lockCapStates runs the queued statements of read, locks the state rows of
// the tenants, and reads their grants, in one round trip. The time comes from
// the database after the locks, so it does not go back between two callers.
func lockCapStates(ctx context.Context, tx pgx.Tx, read *pgx.Batch, region string, tenantIDs []int64) (map[int64]*capState, time.Time, error) {
	states := make(map[int64]*capState, len(tenantIDs))
	var now time.Time
	read.Queue(`
SELECT tenant_id, sustained, burst_remaining_ns, last_assessed_at
FROM realtime_connection_cap_states
WHERE region = $1 AND tenant_id = ANY($2::bigint[])
ORDER BY tenant_id
FOR UPDATE`, region, tenantIDs).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var tenantID, burstNanos int64
			state := &capState{burst: cache.BurstSlotState{BurstBudget: ConnectionBurstBudget}}
			if err := rows.Scan(&tenantID, &state.burst.Sustained, &burstNanos, &state.burst.LastAssessed); err != nil {
				return err
			}
			state.burst.BurstRemaining = min(time.Duration(burstNanos), ConnectionBurstBudget)
			states[tenantID] = state
		}
		return rows.Err()
	})
	read.Queue(`
SELECT tenant_id, holder_id, allocated, used, expires_at
FROM realtime_connection_grants
WHERE region = $1 AND tenant_id = ANY($2::bigint[])
ORDER BY expires_at`, region, tenantIDs).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var tenantID int64
			var grant capGrant
			if err := rows.Scan(&tenantID, &grant.holderID, &grant.allocated, &grant.used, &grant.expiresAt); err != nil {
				return err
			}
			if state := states[tenantID]; state != nil {
				state.grants = append(state.grants, grant)
			}
		}
		return rows.Err()
	})
	read.Queue(`SELECT clock_timestamp()`).QueryRow(func(row pgx.Row) error { return row.Scan(&now) })
	if err := tx.SendBatch(ctx, read).Close(); err != nil {
		return nil, time.Time{}, fmt.Errorf("connection grant lock state: %w", err)
	}
	return states, now, nil
}

func queueCharges(write *pgx.Batch, region string, states map[int64]*capState) {
	tenantIDs := make([]int64, 0, len(states))
	remaining := make([]int64, 0, len(states))
	assessed := make([]time.Time, 0, len(states))
	for tenantID, state := range states {
		tenantIDs = append(tenantIDs, tenantID)
		remaining = append(remaining, int64(state.burst.BurstRemaining))
		assessed = append(assessed, state.burst.LastAssessed)
	}
	write.Queue(`
UPDATE realtime_connection_cap_states AS s
SET burst_remaining_ns = c.remaining, last_assessed_at = c.assessed, updated_at = c.assessed
FROM unnest($2::bigint[], $3::bigint[], $4::timestamptz[]) AS c(tenant_id, remaining, assessed)
WHERE s.region = $1 AND s.tenant_id = c.tenant_id`, region, tenantIDs, remaining, assessed)
}

func queuePruneGrants(write *pgx.Batch, tenantID int64, region string, now time.Time) {
	write.Queue(`
DELETE FROM realtime_connection_grants
WHERE tenant_id = $1 AND region = $2 AND expires_at <= $3`, tenantID, region, now)
}

func (s *postgresGrantStore) Renew(ctx context.Context, req grantRenewRequest) (map[int64]struct{}, error) {
	if req.Region == "" || req.HolderID == "" || req.Lease <= 0 {
		return nil, fmt.Errorf("invalid connection grant renewal")
	}
	if len(req.Grants) == 0 {
		return map[int64]struct{}{}, nil
	}
	tenantIDs := make([]int64, 0, len(req.Grants))
	used := make([]int64, 0, len(req.Grants))
	for _, grant := range req.Grants {
		if grant.TenantID <= 0 || grant.Used < 0 {
			return nil, fmt.Errorf("invalid connection grant renewal entry")
		}
		tenantIDs = append(tenantIDs, grant.TenantID)
		used = append(used, grant.Used)
	}

	renewed := make(map[int64]struct{}, len(req.Grants))
	err := s.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		// Without the lock, a Sync of another server could read the old end of
		// a lease that this renewal extends, and give its places away.
		states, now, err := lockCapStates(ctx, tx, &pgx.Batch{}, req.Region, tenantIDs)
		if err != nil {
			return err
		}
		// The time until now belongs to the old count.
		for _, state := range states {
			state.charge(now)
		}
		write := &pgx.Batch{}
		queueCharges(write, req.Region, states)
		write.Queue(`
UPDATE realtime_connection_grants AS g
SET used = r.used,
    expires_at = clock_timestamp() + $5 * interval '1 microsecond',
    updated_at = clock_timestamp()
FROM unnest($3::bigint[], $4::bigint[]) AS r(tenant_id, used)
WHERE g.region = $1
  AND g.holder_id = $2
  AND g.tenant_id = r.tenant_id
  AND g.expires_at > clock_timestamp()
RETURNING g.tenant_id`,
			req.Region, req.HolderID, tenantIDs, used, req.Lease.Microseconds(),
		).Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var tenantID int64
				if err := rows.Scan(&tenantID); err != nil {
					return err
				}
				renewed[tenantID] = struct{}{}
			}
			return rows.Err()
		})
		if err := tx.SendBatch(ctx, write).Close(); err != nil {
			return fmt.Errorf("connection grant renew: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return renewed, nil
}
