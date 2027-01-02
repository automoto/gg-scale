package fleet_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// fakeBackend lets each test script backend behaviour without standing up a
// real backend. allocateImpl is invoked on each Allocate call so tests can
// assert retry semantics; watchImpl supplies the StatusUpdate stream.
type fakeBackend struct {
	mu             sync.Mutex
	name           string
	allocateCalls  int
	deallocateIDs  []fleet.AllocationID
	deallocateRefs []string
	allocateImpl   func(int) (*fleet.Allocation, error)
	watchImpl      func() <-chan fleet.StatusUpdate
	deallocateImpl func(context.Context, fleet.AllocationID, string) error
	// allocateCtx ends each Allocate call at the end of its context.
	allocateCtx bool
}

func (f *fakeBackend) Name() string { return f.name }

func (f *fakeBackend) Allocate(ctx context.Context, _ *fleet.Connection, _ fleet.AllocationRequest) (*fleet.Allocation, error) {
	f.mu.Lock()
	f.allocateCalls++
	n := f.allocateCalls
	f.mu.Unlock()
	if !f.allocateCtx {
		return f.allocateImpl(n)
	}
	// The call ends with its context, as a plugin call does.
	type answer struct {
		a   *fleet.Allocation
		err error
	}
	done := make(chan answer, 1)
	go func() {
		a, err := f.allocateImpl(n)
		done <- answer{a, err}
	}()
	select {
	case got := <-done:
		return got.a, got.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *fakeBackend) Deallocate(ctx context.Context, _ *fleet.Connection, id fleet.AllocationID, ref string) error {
	f.mu.Lock()
	f.deallocateIDs = append(f.deallocateIDs, id)
	f.deallocateRefs = append(f.deallocateRefs, ref)
	f.mu.Unlock()
	if f.deallocateImpl != nil {
		return f.deallocateImpl(ctx, id, ref)
	}
	return nil
}

func (f *fakeBackend) Status(_ context.Context, _ *fleet.Connection, _ fleet.AllocationID, _ string) (fleet.Status, error) {
	return fleet.StatusReady, nil
}

func (f *fakeBackend) Watch(_ context.Context, _ *fleet.Connection, _ fleet.AllocationID, _ string) (<-chan fleet.StatusUpdate, error) {
	if f.watchImpl == nil {
		ch := make(chan fleet.StatusUpdate)
		close(ch)
		return ch, nil
	}
	return f.watchImpl(), nil
}

func (f *fakeBackend) HealthCheck(_ context.Context, _ *fleet.Connection) error { return nil }

// fakeStore is an in-memory replacement for the Postgres-backed store. It
// hands out monotonic IDs and lets tests inspect the persisted lifecycle.
type fakeStore struct {
	mu                 sync.Mutex
	next               fleet.AllocationID
	allocations        map[fleet.AllocationID]*fleet.Allocation
	events             []fleet.Event
	markReadyErr       error
	markReadyCancel    context.CancelFunc
	markFailedIDs      []fleet.AllocationID
	markFailedMayRun   bool
	markFailedActive   bool
	markFailedDeadline bool
	// recheck is the second read of the connection in the insert.
	recheck func(ref fleet.ConnectionRef) (*fleet.Connection, error)
	// onMarkReady changes the row before MarkReady answers.
	onMarkReady func(a *fleet.Allocation)
	// releaseErr is the answer of Release, when set.
	releaseErr error
}

func newFakeStore() *fakeStore {
	return &fakeStore{allocations: map[fleet.AllocationID]*fleet.Allocation{}}
}

func (s *fakeStore) InsertPending(_ context.Context, req fleet.AllocationRequest, backend string, ref *fleet.ConnectionRef) (fleet.AllocationID, *fleet.Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var conn *fleet.Connection
	var connID *int64
	if ref != nil {
		if s.recheck == nil {
			return 0, nil, errors.New("fake store: no second read of the connection")
		}
		c, err := s.recheck(*ref)
		if err != nil {
			return 0, nil, err
		}
		conn, connID = c, &c.ID
	}
	if req.MaxLive > 0 && s.countLive(req.ProjectID) >= int64(req.MaxLive) {
		return 0, nil, fleet.ErrLiveAllocationLimit
	}
	s.next++
	a := &fleet.Allocation{
		ID:           s.next,
		TenantID:     req.TenantID,
		ProjectID:    req.ProjectID,
		FleetID:      req.FleetID,
		Backend:      backend,
		Region:       req.Region,
		Status:       fleet.StatusPending,
		Metadata:     fleet.RowMetadataForTest(req),
		ConnectionID: connID,
		RequestedAt:  time.Now(),
	}
	s.allocations[s.next] = a
	return s.next, conn, nil
}

func (s *fakeStore) MarkReady(_ context.Context, id fleet.AllocationID, ref, address string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.markReadyCancel != nil {
		s.markReadyCancel()
	}
	if s.onMarkReady != nil {
		s.onMarkReady(s.allocations[id])
	}
	if s.markReadyErr != nil {
		return s.markReadyErr
	}
	a, ok := s.allocations[id]
	if !ok {
		return fleet.ErrNotFound
	}
	a.BackendRef = ref
	a.Address = address
	a.Status = fleet.StatusReady
	return nil
}

func (s *fakeStore) MarkFailed(ctx context.Context, id fleet.AllocationID, ref string, mayRun bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markFailedIDs = append(s.markFailedIDs, id)
	s.markFailedMayRun = mayRun
	s.markFailedActive = ctx.Err() == nil
	_, s.markFailedDeadline = ctx.Deadline()
	a, ok := s.allocations[id]
	if !ok {
		return fleet.ErrNotFound
	}
	// As the query: a released row stays, unless a server may run and the
	// row was ended with no reference.
	if a.Status == fleet.StatusShutdown && (!mayRun || a.BackendRef != "") {
		if mayRun {
			return fleet.ErrRowNotLive
		}
		return nil
	}
	a.Status = fleet.StatusFailed
	if ref != "" {
		a.BackendRef = ref
	}
	return nil
}

func (s *fakeStore) Release(_ context.Context, id fleet.AllocationID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releaseErr != nil {
		return false, s.releaseErr
	}
	a, ok := s.allocations[id]
	if !ok {
		return false, fleet.ErrNotFound
	}
	if a.Status == fleet.StatusShutdown {
		return false, nil
	}
	a.Status = fleet.StatusShutdown
	return true, nil
}

func (s *fakeStore) ReleasePendingWithoutRef(_ context.Context, id fleet.AllocationID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.allocations[id]
	if !ok || a.Status != fleet.StatusPending || a.BackendRef != "" {
		return false, nil
	}
	a.Status = fleet.StatusShutdown
	return true, nil
}

func (s *fakeStore) DeletePendingWithoutRef(_ context.Context, id fleet.AllocationID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.allocations[id]; ok && a.Status == fleet.StatusPending && a.BackendRef == "" {
		delete(s.allocations, id)
	}
	return nil
}

// MarkNotUsed keeps the row failed and live with the reference, with the
// mark of a start that did not use its connection.
func (s *fakeStore) MarkNotUsed(_ context.Context, id fleet.AllocationID, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markFailedIDs = append(s.markFailedIDs, id)
	s.markFailedMayRun = true
	a, ok := s.allocations[id]
	if !ok {
		return fleet.ErrNotFound
	}
	a.Status = fleet.StatusFailed
	if ref != "" {
		a.BackendRef = ref
	}
	a.Metadata = maps.Clone(a.Metadata)
	if a.Metadata == nil {
		a.Metadata = map[string]string{}
	}
	a.Metadata[fleet.ConnectionNotUsedLabel] = "true"
	return nil
}

func (s *fakeStore) setLabel(id fleet.AllocationID, key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.allocations[id]
	a.Metadata = maps.Clone(a.Metadata)
	if a.Metadata == nil {
		a.Metadata = map[string]string{}
	}
	a.Metadata[key] = value
}

func (s *fakeStore) Get(_ context.Context, id fleet.AllocationID) (*fleet.Allocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.allocations[id]
	if !ok {
		return nil, fleet.ErrNotFound
	}
	clone := *a
	return &clone, nil
}

func (s *fakeStore) List(_ context.Context, projectID int64, includeTerminal bool, limit, offset int) ([]*fleet.Allocation, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matched []*fleet.Allocation
	for _, a := range s.allocations {
		if a.ProjectID != projectID {
			continue
		}
		if !includeTerminal && a.Status.IsTerminal() {
			continue
		}
		clone := *a
		matched = append(matched, &clone)
	}
	total := int64(len(matched))
	if offset >= len(matched) {
		return nil, total, nil
	}
	end := offset + limit
	if end > len(matched) {
		end = len(matched)
	}
	return matched[offset:end], total, nil
}

// countLive counts the live allocations of the project. The caller holds mu.
func (s *fakeStore) countLive(projectID int64) int64 {
	var n int64
	for _, a := range s.allocations {
		if a.ProjectID == projectID && !a.Status.IsTerminal() {
			n++
		}
	}
	return n
}

func (s *fakeStore) AppendEvent(_ context.Context, id fleet.AllocationID, status fleet.Status, address, errMessage string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, fleet.Event{
		ID:           int64(len(s.events) + 1),
		AllocationID: id,
		Status:       status,
		Address:      address,
		ErrMessage:   errMessage,
	})
	return nil
}

func (s *fakeStore) ListEvents(_ context.Context, id fleet.AllocationID, limit int) ([]fleet.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []fleet.Event
	for i := len(s.events) - 1; i >= 0 && len(out) < limit; i-- {
		if s.events[i].AllocationID == id {
			out = append(out, s.events[i])
		}
	}
	return out, nil
}

func (s *fakeStore) BackendsForTenant(_ context.Context) ([]fleet.BackendStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := map[string]int64{}
	for _, a := range s.allocations {
		counts[a.Backend]++
	}
	var out []fleet.BackendStats
	for name, c := range counts {
		out = append(out, fleet.BackendStats{Name: name, AllocationCount: c})
	}
	return out, nil
}

// fakeFleetStore is a tiny in-memory FleetStore for manager tests. Tests
// seed it with one fleet whose Backend matches the fakeBackend's name; the
// manager resolves req.FleetID against this map before dispatching.
type fakeFleetStore struct {
	mu     sync.Mutex
	next   int64
	byID   map[int64]*fleet.Fleet
	byName map[string]*fleet.Fleet
}

func newFakeFleetStore() *fakeFleetStore {
	return &fakeFleetStore{byID: map[int64]*fleet.Fleet{}, byName: map[string]*fleet.Fleet{}}
}

func (s *fakeFleetStore) seed(projectID int64, name, backend string, cfg map[string]string) *fleet.Fleet {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	f := &fleet.Fleet{ID: s.next, TenantID: 1, ProjectID: projectID, Name: name, Backend: backend, Config: cfg}
	s.byID[s.next] = f
	s.byName[name] = f
	return f
}

func (s *fakeFleetStore) GetByID(_ context.Context, id int64) (*fleet.Fleet, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.byID[id]; ok {
		return f, nil
	}
	return nil, fleet.ErrFleetNotFound
}

func (s *fakeFleetStore) GetByName(_ context.Context, _ int64, name string) (*fleet.Fleet, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.byName[name]; ok {
		return f, nil
	}
	return nil, fleet.ErrFleetNotFound
}

func (s *fakeFleetStore) ListForProject(_ context.Context, projectID int64) ([]*fleet.Fleet, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*fleet.Fleet
	for _, f := range s.byID {
		if f.ProjectID == projectID {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *fakeFleetStore) ListDeletedForProject(_ context.Context, _ int64) ([]*fleet.Fleet, error) {
	return nil, nil
}

// newFakeFleetStoreSeed returns a fleet store seeded with one row whose
// Backend matches backendName, so sampleReq() (which uses FleetID=1)
// resolves cleanly inside the manager.
func newFakeFleetStoreSeed(backendName string) *fakeFleetStore {
	fs := newFakeFleetStore()
	fs.seed(2, "default", backendName, map[string]string{})
	return fs
}

func sampleReq() fleet.AllocationRequest {
	return fleet.AllocationRequest{
		TenantID:  1,
		ProjectID: 2,
		FleetID:   1, // matches the seeded "default" fleet (first row inserted by newTestManager)
		Region:    "us-east-1",
		GameMode:  "deathmatch",
		Capacity:  16,
	}
}

func TestManager_Allocate_persists_pending_then_ready(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{
		name: "fake",
		allocateImpl: func(_ int) (*fleet.Allocation, error) {
			return &fleet.Allocation{BackendRef: "container-abc", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
		},
	}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Retries: 0, Clock: zeroClock})

	got, err := mgr.Allocate(context.Background(), sampleReq())
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusReady, got.Status)
	assert.Equal(t, "container-abc", got.BackendRef)
	assert.Equal(t, "10.0.0.1:7777", got.Address)

	persisted, err := store.Get(context.Background(), got.ID)
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusReady, persisted.Status)
}

func TestManager_Allocate_retries_then_succeeds(t *testing.T) {
	store := newFakeStore()
	backend := &cleanupBackend{fakeBackend: &fakeBackend{
		name: "fake",
		allocateImpl: func(attempt int) (*fleet.Allocation, error) {
			if attempt < 3 {
				return nil, errors.New("transient")
			}
			return &fleet.Allocation{BackendRef: "ok", Address: "10.0.0.2:7777", Status: fleet.StatusReady}, nil
		},
	}}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Retries: 3, Clock: zeroClock})

	got, err := mgr.Allocate(context.Background(), sampleReq())
	require.NoError(t, err)
	assert.Equal(t, 3, backend.allocateCalls)
	assert.Equal(t, fleet.StatusReady, got.Status)
}

func TestManager_Allocate_with_no_free_server(t *testing.T) {
	full := fmt.Errorf("agones: %w", fleet.ErrCapacity)
	for name, tc := range map[string]struct {
		answers []error // the last one repeats
		calls   int
		rows    []fleet.Status
	}{
		"should leave no row":                            {[]error{full}, 1, nil},
		"should end as failed after an earlier lost try": {[]error{errors.New("timeout"), full}, 3, []fleet.Status{fleet.StatusFailed}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			backend := &cleanupBackend{fakeBackend: &fakeBackend{name: "fake", allocateImpl: func(call int) (*fleet.Allocation, error) {
				return nil, tc.answers[min(call, len(tc.answers))-1]
			}}}
			mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Retries: 2, Clock: zeroClock})

			_, err := mgr.Allocate(context.Background(), sampleReq())

			require.ErrorIs(t, err, fleet.ErrCapacity)
			var rows []fleet.Status
			for _, row := range store.allocations {
				rows = append(rows, row.Status)
			}
			assert.Equal(t, []any{tc.calls, tc.rows}, []any{backend.allocateCalls, rows})
		})
	}
}

func TestManager_Allocate_marks_failed_after_exhausting_retries(t *testing.T) {
	store := newFakeStore()
	backend := &cleanupBackend{fakeBackend: &fakeBackend{
		name: "fake",
		allocateImpl: func(_ int) (*fleet.Allocation, error) {
			return nil, errors.New("backend down")
		},
	}}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Retries: 2, Clock: zeroClock})

	got, err := mgr.Allocate(context.Background(), sampleReq())
	require.Error(t, err)
	require.Nil(t, got)
	assert.Equal(t, 3, backend.allocateCalls, "1 initial attempt + 2 retries")

	// Find the persisted row (we didn't get its ID back since Allocate
	// failed) — the fakeStore assigned id=1.
	persisted, err := store.Get(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusFailed, persisted.Status)
}

func TestManager_Allocate_markReadyFailureCleansBackendAndPersistsFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	markReadyErr := errors.New("database unavailable")
	cleanupErr := errors.New("backend cleanup failed")
	store := newFakeStore()
	store.markReadyErr = markReadyErr
	store.markReadyCancel = cancel
	var cleanupContextActive, cleanupHasDeadline bool
	backend := &fakeBackend{
		name: "fake",
		allocateImpl: func(_ int) (*fleet.Allocation, error) {
			return &fleet.Allocation{BackendRef: "container-orphan", Address: "10.0.0.9:7777", Status: fleet.StatusReady}, nil
		},
		deallocateImpl: func(cleanupCtx context.Context, _ fleet.AllocationID, _ string) error {
			cleanupContextActive = cleanupCtx.Err() == nil
			_, cleanupHasDeadline = cleanupCtx.Deadline()
			return cleanupErr
		},
	}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})

	got, err := mgr.Allocate(ctx, sampleReq())

	require.ErrorIs(t, err, markReadyErr)
	assert.NotErrorIs(t, err, cleanupErr)
	assert.Nil(t, got)
	assert.Equal(t, []fleet.AllocationID{1}, backend.deallocateIDs)
	assert.Equal(t, []string{"container-orphan"}, backend.deallocateRefs)
	assert.True(t, cleanupContextActive)
	assert.True(t, cleanupHasDeadline)
	assert.Equal(t, []fleet.AllocationID{1}, store.markFailedIDs)
	assert.True(t, store.markFailedActive)
	assert.True(t, store.markFailedDeadline)
	persisted, getErr := store.Get(context.Background(), 1)
	require.NoError(t, getErr)
	assert.Equal(t, fleet.StatusFailed, persisted.Status)
	events, eventErr := store.ListEvents(context.Background(), 1, 10)
	require.NoError(t, eventErr)
	require.NotEmpty(t, events)
	assert.Equal(t, fleet.StatusFailed, events[0].Status)
	assert.Contains(t, events[0].ErrMessage, "container-orphan")
	assert.Contains(t, events[0].ErrMessage, cleanupErr.Error())
}

func TestManager_Deallocate_calls_backend_and_releases_row(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{
		name: "fake",
		allocateImpl: func(_ int) (*fleet.Allocation, error) {
			return &fleet.Allocation{BackendRef: "ref-1", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
		},
	}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	a, err := mgr.Allocate(context.Background(), sampleReq())
	require.NoError(t, err)

	require.NoError(t, mgr.Deallocate(context.Background(), a.ID))
	assert.Equal(t, []fleet.AllocationID{a.ID}, backend.deallocateIDs)

	persisted, err := store.Get(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusShutdown, persisted.Status)
}

func TestManager_Watch_pipes_backend_updates_to_caller(t *testing.T) {
	store := newFakeStore()
	src := make(chan fleet.StatusUpdate, 3)
	src <- fleet.StatusUpdate{Status: fleet.StatusAllocating}
	src <- fleet.StatusUpdate{Status: fleet.StatusReady, Address: "10.0.0.3:7777"}
	close(src)

	backend := &fakeBackend{
		name: "fake",
		allocateImpl: func(_ int) (*fleet.Allocation, error) {
			return &fleet.Allocation{BackendRef: "ref-2", Address: "10.0.0.3:7777", Status: fleet.StatusReady}, nil
		},
		watchImpl: func() <-chan fleet.StatusUpdate { return src },
	}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	a, err := mgr.Allocate(context.Background(), sampleReq())
	require.NoError(t, err)

	out, err := mgr.Watch(context.Background(), a.ID)
	require.NoError(t, err)

	got := drainStatuses(t, out)
	assert.Equal(t, []fleet.Status{fleet.StatusAllocating, fleet.StatusReady}, got)
}

func TestManager_Allocate_appends_pending_and_ready_events(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{
		name: "fake",
		allocateImpl: func(_ int) (*fleet.Allocation, error) {
			return &fleet.Allocation{BackendRef: "ref", Address: "1.2.3.4:1", Status: fleet.StatusReady}, nil
		},
	}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	a, err := mgr.Allocate(context.Background(), sampleReq())
	require.NoError(t, err)

	events, err := mgr.ListEvents(context.Background(), a.ID, 10)
	require.NoError(t, err)
	require.Len(t, events, 2)
	// Newest first.
	assert.Equal(t, fleet.StatusReady, events[0].Status)
	assert.Equal(t, "1.2.3.4:1", events[0].Address)
	assert.Equal(t, fleet.StatusPending, events[1].Status)
}

func TestManager_Allocate_appends_failed_event_after_exhausting_retries(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{
		name: "fake",
		allocateImpl: func(_ int) (*fleet.Allocation, error) {
			return nil, errors.New("backend down")
		},
	}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Retries: 1, Clock: zeroClock})
	_, err := mgr.Allocate(context.Background(), sampleReq())
	require.Error(t, err)

	events, err := mgr.ListEvents(context.Background(), 1, 10)
	require.NoError(t, err)
	require.NotEmpty(t, events)
	assert.Equal(t, fleet.StatusFailed, events[0].Status)
	assert.Contains(t, events[0].ErrMessage, "backend down")
}

func zeroClock(_ int) time.Duration { return 0 }

func drainStatuses(t *testing.T, ch <-chan fleet.StatusUpdate) []fleet.Status {
	t.Helper()
	var out []fleet.Status
	timeout := time.After(2 * time.Second)
	for {
		select {
		case u, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, u.Status)
		case <-timeout:
			t.Fatal("timed out draining status channel")
			return out
		}
	}
}

func TestManagerDeallocatesKnownResolutionWithoutOptionalCleaner(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{name: "fake", allocateImpl: func(int) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "ref-1", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
	}}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	req := sampleReq()
	req.Labels = map[string]string{"ggscale.dev/resolution-id": "mm_known"}
	a, err := mgr.Allocate(t.Context(), req)
	if !assert.NoError(t, err) {
		return
	}

	err = mgr.Deallocate(t.Context(), a.ID)

	assert.NoError(t, err)
	assert.Equal(t, []string{"ref-1"}, backend.deallocateRefs)
}

func TestManagerRetainsUnknownResolutionWithoutOptionalCleaner(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{name: "fake"}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	req := sampleReq()
	req.Labels = map[string]string{"ggscale.dev/resolution-id": "mm_unknown"}
	id, _, err := store.InsertPending(t.Context(), req, backend.name, nil)
	if !assert.NoError(t, err) {
		return
	}
	store.allocations[id].RequestedAt = staleStart

	err = mgr.Deallocate(t.Context(), id)

	assert.ErrorIs(t, err, fleet.ErrUnsupported)
	a, err := store.Get(t.Context(), id)
	if assert.NoError(t, err) {
		assert.Equal(t, fleet.StatusPending, a.Status)
	}
}

type cleanupBackend struct {
	*fakeBackend
	cleanupErr     error
	cleanupProject int64
}

func (b *cleanupBackend) CleanupResolution(_ context.Context, _ *fleet.Connection, projectID int64, _ string, _ map[string]string) error {
	b.cleanupProject = projectID
	return b.cleanupErr
}

func TestManagerResolutionCleanup_should_pass_the_project_of_the_allocation(t *testing.T) {
	backend := &cleanupBackend{fakeBackend: &fakeBackend{name: "fake", allocateImpl: func(int) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "ref-1", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
	}}}
	mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	req := sampleReq()
	req.Labels = map[string]string{"ggscale.dev/resolution-id": "mm_cleanup"}
	a, err := mgr.Allocate(t.Context(), req)
	if !assert.NoError(t, err) {
		return
	}

	err = mgr.Deallocate(t.Context(), a.ID)

	assert.Equal(t, []any{nil, req.ProjectID}, []any{err, backend.cleanupProject})
}

func TestManagerResolutionCleanupHandlesMissingFleetAndAuditsShutdown(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing fleet", true: "missing fleet"}[missing], func(t *testing.T) {
			store := newFakeStore()
			backend := &cleanupBackend{fakeBackend: &fakeBackend{name: "fake", allocateImpl: func(int) (*fleet.Allocation, error) {
				return &fleet.Allocation{BackendRef: "ref-1", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
			}}}
			fleets := newFakeFleetStoreSeed(backend.name)
			mgr := fleet.NewManager(store, fleets, backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
			req := sampleReq()
			req.Labels = map[string]string{"ggscale.dev/resolution-id": "mm_cleanup"}
			a, err := mgr.Allocate(t.Context(), req)
			if !assert.NoError(t, err) {
				return
			}
			if missing {
				clear(fleets.byID)
			}

			err = mgr.Deallocate(t.Context(), a.ID)
			if !assert.NoError(t, err) {
				return
			}
			if missing {
				assert.Equal(t, []string{"ref-1"}, backend.deallocateRefs)
			}
			assert.Equal(t, fleet.StatusShutdown, store.events[len(store.events)-1].Status)
		})
	}
}

func TestManager_Allocate_should_refuse_a_deleted_fleet(t *testing.T) {
	backend := &fakeBackend{name: "fake"}
	fleets := newFakeFleetStoreSeed(backend.name)
	deletedAt := time.Now()
	fleets.byID[1].DeletedAt = &deletedAt
	mgr := fleet.NewManager(newFakeStore(), fleets, backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Retries: 0, Clock: zeroClock})

	_, err := mgr.Allocate(context.Background(), sampleReq())

	assert.ErrorIs(t, err, fleet.ErrFleetNotFound)
}

func TestManager_Allocate_should_refuse_a_fleet_of_another_project(t *testing.T) {
	backend := &fakeBackend{name: "fake"}
	fleets := newFakeFleetStoreSeed(backend.name)
	fleets.byID[1].ProjectID = 3
	store := newFakeStore()
	mgr := fleet.NewManager(store, fleets, backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Retries: 0, Clock: zeroClock})

	_, err := mgr.Allocate(context.Background(), sampleReq())

	assert.Equal(t, []any{true, 0, 0}, []any{errors.Is(err, fleet.ErrFleetNotFound), backend.allocateCalls, len(store.allocations)})
}

func TestManagerAllocate_plugin_backend_names(t *testing.T) {
	cases := []struct {
		name    string
		stored  string
		running string
		wantErr bool
	}{
		{"should_allocate_when_stored_name_equals_running_name", "plugin:example", "plugin:example", false},
		{"should_allocate_when_stored_bare_plugin_and_running_any_plugin", "plugin", "plugin:example", false},
		{"should_refuse_when_stored_plugin_name_differs", "plugin:other", "plugin:example", true},
		{"should_refuse_when_stored_bare_plugin_and_running_agones", "plugin", fleet.AgonesBackend, true},
		{"should_refuse_when_stored_agones_and_running_plugin", fleet.AgonesBackend, "plugin:example", true},
		{"should_refuse_when_stored_old_agones_name_and_running_agones", "agones", fleet.AgonesBackend, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeBackend{name: tc.running, allocateImpl: func(int) (*fleet.Allocation, error) {
				return &fleet.Allocation{BackendRef: "ref", Address: "127.0.0.1:1", Status: fleet.StatusReady}, nil
			}}
			mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed(tc.stored), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})

			_, err := mgr.Allocate(context.Background(), sampleReq())

			if tc.wantErr {
				assert.ErrorIs(t, err, fleet.ErrFleetBackendMismatch)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// staleStart is the request time of a pending row whose start no live host
// still runs.
var staleStart = time.Now().Add(-16 * time.Minute)

// While the start of a pending row with no reference can still run, a stop
// is refused: releasing the row would leave the server that the start makes
// with no live row. No plugin call is made.
func TestManager_Deallocate_should_refuse_a_pending_row_whose_start_can_still_run(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{name: "fake"}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	id, _, err := store.InsertPending(t.Context(), sampleReq(), backend.name, nil)
	require.NoError(t, err)

	err = mgr.Deallocate(t.Context(), id)

	a, getErr := store.Get(t.Context(), id)
	require.NoError(t, getErr)
	assert.Equal(t, []any{true, 0, fleet.StatusPending}, []any{errors.Is(err, fleet.ErrStartInProgress), len(backend.deallocateRefs), a.Status})
}

// FLEET_START_TIMEOUT with a margin of 5 minutes decides when a start can no
// longer run.
func TestManager_Deallocate_should_take_the_stale_start_age_of_the_options(t *testing.T) {
	tests := map[string]struct {
		start      time.Duration
		inProgress bool
	}{
		"row younger than the age": {start: 4 * time.Minute, inProgress: true},
		"row older than the age":   {start: 2 * time.Minute, inProgress: false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			backend := &fakeBackend{name: "fake"}
			mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock, StartTimeout: tt.start})
			id, _, err := store.InsertPending(t.Context(), sampleReq(), backend.name, nil)
			require.NoError(t, err)
			store.allocations[id].RequestedAt = time.Now().Add(-8 * time.Minute)

			err = mgr.Deallocate(t.Context(), id)

			assert.Equal(t, tt.inProgress, errors.Is(err, fleet.ErrStartInProgress))
		})
	}
}

func TestManager_StaleRowAge_should_add_the_clock_margin_to_the_stale_start_age(t *testing.T) {
	mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed("fake"), &fakeBackend{name: "fake"}, fleet.ManagerOptions{Grants: &fakeGrants{}, StartTimeout: 15 * time.Minute})

	assert.Equal(t, 25*time.Minute, mgr.StaleRowAge())
}

// A pending row with no backend ref whose start is stale still gets its
// backend call (a plugin can track the server by allocation id), then it is
// released only while it is still pending with no ref.
func TestManager_Deallocate_pending_row_with_no_ref(t *testing.T) {
	cases := []struct {
		name       string
		backendErr error
		wantErr    bool
		wantStatus fleet.Status
	}{
		{"should_call_the_backend_and_release_the_row", nil, false, fleet.StatusShutdown},
		{"should_keep_the_row_when_the_backend_fails", errors.New("plugin down"), true, fleet.StatusPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			backend := &fakeBackend{name: "fake", deallocateImpl: func(context.Context, fleet.AllocationID, string) error {
				return tc.backendErr
			}}
			mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
			id, _, err := store.InsertPending(t.Context(), sampleReq(), backend.name, nil)
			require.NoError(t, err)
			store.allocations[id].RequestedAt = staleStart

			err = mgr.Deallocate(t.Context(), id)

			a, getErr := store.Get(t.Context(), id)
			require.NoError(t, getErr)
			assert.Equal(t, []any{tc.wantErr, []string{""}, tc.wantStatus},
				[]any{err != nil, backend.deallocateRefs, a.Status})
		})
	}
}

func TestManager_Deallocate_should_add_a_shutdown_event_with_no_address_for_a_pending_row_with_no_ref(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{name: "fake"}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	id, _, err := store.InsertPending(t.Context(), sampleReq(), backend.name, nil)
	require.NoError(t, err)
	store.allocations[id].Address = "203.0.113.1:7777"
	store.allocations[id].RequestedAt = staleStart

	require.NoError(t, mgr.Deallocate(t.Context(), id))

	events, _ := store.ListEvents(t.Context(), id, 1)
	assert.Equal(t, []fleet.Event{{ID: 1, AllocationID: id, Status: fleet.StatusShutdown}}, events)
}

// A start on the platform default has no call timeout, so the whole start
// has a time limit: a pending row is then never older than its start.
func TestAllocate_should_end_a_start_on_the_platform_default_at_the_start_timeout(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{name: "fake", allocateImpl: func(int) (*fleet.Allocation, error) {
		time.Sleep(5 * time.Second)
		return nil, errors.New("the call was not ended")
	}}
	backend.allocateCtx = true
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock, StartTimeout: 50 * time.Millisecond})
	begin := time.Now()

	_, err := mgr.Allocate(t.Context(), sampleReq())

	assert.Equal(t, []bool{true, true}, []bool{errors.Is(err, context.DeadlineExceeded), time.Since(begin) < 3*time.Second}, err)
}

// The start answered after its row was already ended (the cleanup job ended
// a stale pending row). The host stops that server; when the stop fails, the
// row comes back as a failed row that may run, with the reference.
func TestAllocate_should_bring_back_the_row_when_the_stop_after_an_ended_row_fails(t *testing.T) {
	store := newFakeStore()
	store.markReadyErr = fleet.ErrNotPending
	backend := &fakeBackend{name: "fake", allocateImpl: readyAnswer, deallocateImpl: func(context.Context, fleet.AllocationID, string) error {
		return errors.New("plugin down")
	}}
	store.onMarkReady = func(a *fleet.Allocation) { a.Status = fleet.StatusShutdown }
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})

	_, err := mgr.Allocate(t.Context(), sampleReq())

	require.Error(t, err)
	a, getErr := store.Get(t.Context(), 1)
	require.NoError(t, getErr)
	assert.Equal(t, []any{fleet.StatusFailed, true, "ref-1"}, []any{a.Status, store.markFailedMayRun, a.BackendRef})
}

// staleGetStore returns a pending row with no ref on the first Get, while the
// stored row is already ready with a ref: MarkReady committed between the
// read and the release.
type staleGetStore struct {
	*fakeStore
	reads int
}

func (s *staleGetStore) Get(ctx context.Context, id fleet.AllocationID) (*fleet.Allocation, error) {
	a, err := s.fakeStore.Get(ctx, id)
	s.reads++
	if err == nil && s.reads == 1 {
		a.Status, a.BackendRef, a.RequestedAt = fleet.StatusPending, "", staleStart
	}
	return a, err
}

func TestManager_Deallocate_should_stop_the_server_when_mark_ready_wins_the_race(t *testing.T) {
	cases := []struct {
		name       string
		backendErr error
		wantErr    bool
		wantStatus fleet.Status
	}{
		{"should_call_the_backend_with_the_real_ref_and_release", nil, false, fleet.StatusShutdown},
		{"should_keep_the_row_ready_when_the_backend_fails", errors.New("delete failed"), true, fleet.StatusReady},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &staleGetStore{fakeStore: newFakeStore()}
			backend := &fakeBackend{name: "fake", deallocateImpl: func(_ context.Context, _ fleet.AllocationID, ref string) error {
				if ref == "" {
					return nil
				}
				return tc.backendErr
			}}
			mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
			id, _, err := store.InsertPending(t.Context(), sampleReq(), backend.name, nil)
			require.NoError(t, err)
			require.NoError(t, store.MarkReady(t.Context(), id, "ns/gs-1", "203.0.113.1:7777"))

			err = mgr.Deallocate(t.Context(), id)

			a, getErr := store.fakeStore.Get(t.Context(), id)
			require.NoError(t, getErr)
			assert.Equal(t, []any{tc.wantErr, []string{"", "ns/gs-1"}, tc.wantStatus},
				[]any{err != nil, backend.deallocateRefs, a.Status})
		})
	}
}

// The resolution cleanup can miss a server that is labelled after its list.
// When MarkReady commits between the read and the release, the row is read
// again and the server of its new ref is stopped before the release.
func TestManagerResolutionCleanup_should_stop_the_server_when_mark_ready_wins_the_race(t *testing.T) {
	store := &staleGetStore{fakeStore: newFakeStore()}
	backend := &cleanupBackend{fakeBackend: &fakeBackend{name: "fake"}}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed(backend.name), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	req := sampleReq()
	req.Labels = map[string]string{"ggscale.dev/resolution-id": "mm_race"}
	id, _, err := store.InsertPending(t.Context(), req, backend.name, nil)
	require.NoError(t, err)
	require.NoError(t, store.MarkReady(t.Context(), id, "ns/gs-late", "203.0.113.1:7777"))

	err = mgr.Deallocate(t.Context(), id)

	a, getErr := store.fakeStore.Get(t.Context(), id)
	require.NoError(t, getErr)
	assert.Equal(t, []any{nil, []string{"ns/gs-late"}, fleet.StatusShutdown},
		[]any{err, backend.deallocateRefs, a.Status})
}
