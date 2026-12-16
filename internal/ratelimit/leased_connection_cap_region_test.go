package ratelimit

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests in this file replay counterexamples from the Quint model in
// specs/quint/connection_cap.qnt against two holders that share one store.

const regionTenant = int64(42)

type regionGrantRow struct {
	allocated int64
	used      int64
	expiresAt time.Time
}

// regionGrantStore is an in-memory grantStore for more than one holder. It
// keeps the arithmetic of postgresGrantStore for one tenant, without the
// burst budget.
type regionGrantStore struct {
	mu   sync.Mutex
	now  func() time.Time
	rows map[string]regionGrantRow
	// loseNextSyncResponse makes the next Sync write its row and then
	// return an error, as a commit whose response does not arrive.
	loseNextSyncResponse bool
}

func newRegionGrantStore(now *time.Time) *regionGrantStore {
	return &regionGrantStore{
		now:  func() time.Time { return *now },
		rows: make(map[string]regionGrantRow),
	}
}

func (s *regionGrantStore) Sync(_ context.Context, req grantRequest) (grantResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var otherAllocated, otherUsed int64
	for holder, row := range s.rows {
		if !row.expiresAt.After(now) {
			delete(s.rows, holder)
			continue
		}
		if holder == req.HolderID {
			continue
		}
		otherAllocated += row.allocated
		otherUsed += row.used
	}
	allocated := min(req.Used+req.Requested, max(0, req.Caps.Ceiling-otherAllocated))
	allocated = max(allocated, req.Used)
	if allocated > 0 || req.Used > 0 {
		s.rows[req.HolderID] = regionGrantRow{allocated: allocated, used: req.Used, expiresAt: now.Add(req.Lease)}
	}
	if s.loseNextSyncResponse {
		s.loseNextSyncResponse = false
		return grantResult{}, errors.New("response lost after commit")
	}
	result := grantResult{Allocated: allocated, Current: otherUsed + req.Used}
	if allocated <= req.Used {
		result.Reason = CapRejectCeiling
	}
	return result, nil
}

func (s *regionGrantStore) Renew(_ context.Context, req grantRenewRequest) (map[int64]struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	renewed := make(map[int64]struct{}, len(req.Grants))
	row, ok := s.rows[req.HolderID]
	if !ok || !row.expiresAt.After(now) {
		return renewed, nil
	}
	for _, grant := range req.Grants {
		row.used = grant.Used
		row.expiresAt = now.Add(req.Lease)
		renewed[grant.TenantID] = struct{}{}
	}
	s.rows[req.HolderID] = row
	return renewed, nil
}

func (s *regionGrantStore) Release(_ context.Context, req grantRelease) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, req.HolderID)
	return nil
}

func (s *regionGrantStore) loseNextSync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseNextSyncResponse = true
}

func (s *regionGrantStore) syncResponsePending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loseNextSyncResponse
}

func newRegionHolder(t *testing.T, store grantStore, holderID string, now *time.Time) *LeasedConnectionCap {
	t.Helper()
	holder := newLeasedConnectionCap(store, nil, leasedCapOptions{
		Region:        "us-east",
		HolderID:      holderID,
		Lease:         45 * time.Second,
		RenewInterval: -1,
		Now:           func() time.Time { return *now },
	})
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	return holder
}

// admit acquires n permits and fails the test if one is refused.
func admit(t *testing.T, holder *LeasedConnectionCap, caps CapLimits, n int) {
	t.Helper()
	for range n {
		decision, err := holder.Acquire(context.Background(), regionTenant, caps)
		require.NoError(t, err)
		require.True(t, decision.Allowed)
	}
}

// admitUntilRefused acquires permits until the holder refuses one. It
// returns the permits that came from a grant, not from the emergency
// allowance.
func admitUntilRefused(t *testing.T, holder *LeasedConnectionCap, caps CapLimits) int64 {
	t.Helper()
	var granted int64
	for range 2 * caps.Ceiling {
		decision, err := holder.Acquire(context.Background(), regionTenant, caps)
		require.NoError(t, err)
		if !decision.Allowed {
			return granted
		}
		if !decision.Emergency {
			granted++
		}
	}
	t.Fatal("the holder did not refuse a permit")
	return granted
}

func TestLeasedConnectionCap_region_stays_under_the_ceiling_when_a_sync_response_is_lost(t *testing.T) {
	t.Skip("known gap: a Sync that commits in the store and returns an error leaves the local " +
		"allocation above the store row. See specs/quint/README.md.")

	caps := CapLimits{Sustained: 200, Ceiling: 200}
	tests := []struct {
		name string
		// lose makes holder a lose one Sync response, with 100 permits in
		// use at the start. It returns the permits that a still has in use.
		lose func(t *testing.T, a *LeasedConnectionCap, store *regionGrantStore, now *time.Time) int64
	}{
		{
			name: "in the reclaim of Release",
			lose: func(_ *testing.T, a *LeasedConnectionCap, store *regionGrantStore, _ *time.Time) int64 {
				used := int64(100)
				store.loseNextSync()
				for store.syncResponsePending() {
					_ = a.Release(context.Background(), regionTenant)
					used--
				}
				return used
			},
		},
		{
			name: "in Acquire after the local grant expired",
			lose: func(t *testing.T, a *LeasedConnectionCap, store *regionGrantStore, now *time.Time) int64 {
				for range 30 {
					require.NoError(t, a.Release(context.Background(), regionTenant))
				}
				// Past localGrantValidity (30s), before the store lease (45s).
				*now = now.Add(31 * time.Second)
				store.loseNextSync()
				decision, err := a.Acquire(context.Background(), regionTenant, caps)
				require.NoError(t, err)
				require.True(t, decision.Emergency)
				a.renewAll()
				return 70
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
			store := newRegionGrantStore(&now)
			a := newRegionHolder(t, store, "app-a/boot-1", &now)
			b := newRegionHolder(t, store, "app-b/boot-1", &now)
			admit(t, a, caps, 100)

			usedA := tc.lose(t, a, store, &now)
			usedB := admitUntilRefused(t, b, caps)
			usedA += admitUntilRefused(t, a, caps)

			assert.LessOrEqual(t, usedA+usedB, caps.Ceiling)
		})
	}
}

func TestLeasedConnectionCap_renewal_restores_a_grant_that_expired_in_the_store(t *testing.T) {
	t.Skip("known gap: Renew skips a row that expired, and the renew loop does not Sync it again, " +
		"so other holders get the capacity that this holder still uses. " +
		"See specs/quint/README.md.")

	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	store := newRegionGrantStore(&now)
	a := newRegionHolder(t, store, "app-a/boot-1", &now)
	b := newRegionHolder(t, store, "app-b/boot-1", &now)
	caps := CapLimits{Sustained: 200, Ceiling: 200}
	admit(t, a, caps, 100)
	// The store was not reachable for longer than the lease (45s).
	now = now.Add(46 * time.Second)

	a.renewAll()
	usedB := admitUntilRefused(t, b, caps)

	assert.LessOrEqual(t, 100+usedB, caps.Ceiling)
}
