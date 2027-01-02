//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

// fakeBackend is a minimal fleet.Backend that resolves allocations without a
// real cluster, so these tests exercise Manager + PostgresFleetStore against a
// live Postgres without needing Agones or a plugin subprocess.
type fakeBackend struct{ name string }

func (f fakeBackend) Name() string { return f.name }

func (fakeBackend) Allocate(_ context.Context, _ *fleet.Connection, _ fleet.AllocationRequest) (*fleet.Allocation, error) {
	return &fleet.Allocation{
		BackendRef: "fake-ref-1",
		Address:    "127.0.0.1:7777",
		Status:     fleet.StatusReady,
	}, nil
}

func (fakeBackend) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	return nil
}

func (fakeBackend) Status(context.Context, *fleet.Connection, fleet.AllocationID, string) (fleet.Status, error) {
	return fleet.StatusAllocated, nil
}

func (fakeBackend) Watch(context.Context, *fleet.Connection, fleet.AllocationID, string) (<-chan fleet.StatusUpdate, error) {
	return nil, fleet.ErrUnsupported
}

func (fakeBackend) HealthCheck(context.Context, *fleet.Connection) error { return nil }

// TestManager_resolves_fleet_then_allocates is the load-bearing assertion for
// the fleet-template feature: an operator-authored fleet row in Postgres
// translates into an allocation whose persisted row records the fleet it came
// from. Exercises CreateFleet, Manager.Allocate (fleet lookup +
// backend dispatch), and the allocation store, against a real Postgres.
func TestManager_resolves_fleet_then_allocates(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)

	fleetStore := fleet.NewPostgresFleetStore(pool, nil)
	allocStore := fleet.NewPostgresStore(pool)

	mgr := fleet.NewManager(allocStore, fleetStore, fakeBackend{name: "plugin:agones"}, fleet.ManagerOptions{
		Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{},
	})

	tmpl, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID,
		Name:      "doomerang",
		Backend:   "plugin:agones",
		Config:    map[string]string{"fleet_name": "doomerang"},
	}, actor)
	require.NoError(t, err)

	alloc, err := mgr.Allocate(ctx, fleet.AllocationRequest{
		TenantID:  tenantID,
		ProjectID: projectID,
		FleetID:   tmpl.ID,
		Region:    "local",
		Capacity:  1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Deallocate(ctx, alloc.ID) })

	assert.NotEmpty(t, alloc.BackendRef, "backend ref empty — backend never ran")
	assert.NotEmpty(t, alloc.Address, "address empty — backend never returned one")
	assert.Equal(t, fleet.StatusReady, alloc.Status)

	// The persisted row must carry the fleet_id so the control panel can
	// surface "this allocation came from <fleet>" without joining through
	// metadata.
	persisted, err := mgr.Get(ctx, alloc.ID)
	require.NoError(t, err)
	assert.Equal(t, tmpl.ID, persisted.FleetID, "allocation row must record the fleet it came from")
}

// TestManager_refuses_missing_fleet covers the boundary where a caller passes
// a fleet_id that has been soft-deleted or never existed.
func TestManager_refuses_missing_fleet(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)

	fleetStore := fleet.NewPostgresFleetStore(pool, nil)
	allocStore := fleet.NewPostgresStore(pool)

	mgr := fleet.NewManager(allocStore, fleetStore, fakeBackend{name: "plugin:agones"}, fleet.ManagerOptions{
		Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{},
	})

	_, err := mgr.Allocate(ctx, fleet.AllocationRequest{
		TenantID: tenantID, ProjectID: projectID, FleetID: 9999,
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, fleet.ErrFleetNotFound))
}

// The row of a start records the namespace of the plain config that the
// start sent, so a later label search looks where the server started.
func TestManager_should_record_the_namespace_of_the_start_on_the_row(t *testing.T) {
	// Arrange
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	fleetStore := fleet.NewPostgresFleetStore(pool, nil)
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleetStore, fakeBackend{name: "plugin:agones"}, fleet.ManagerOptions{
		Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{},
	})
	tmpl, err := fleetStore.CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "in-x", Backend: "plugin:agones",
		Config: map[string]string{"fleet_name": "gs", "namespace": "games-x"},
	}, actor)
	require.NoError(t, err)

	// Act
	alloc, err := mgr.Allocate(ctx, fleet.AllocationRequest{TenantID: tenantID, ProjectID: projectID, FleetID: tmpl.ID, Region: "local", Capacity: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Deallocate(ctx, alloc.ID) })

	// Assert
	persisted, err := mgr.Get(ctx, alloc.ID)
	require.NoError(t, err)
	assert.Equal(t, "games-x", persisted.Metadata[fleet.StartNamespaceKey])
}

// gatedBackend holds Allocate open until gate closes, and records every
// Deallocate reference, so a test can release a row during a backend call.
type gatedBackend struct {
	fakeBackend
	gate chan struct{}

	mu          sync.Mutex
	deallocated []string
}

func (b *gatedBackend) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	<-b.gate
	return b.fakeBackend.Allocate(ctx, conn, req)
}

func (b *gatedBackend) Deallocate(_ context.Context, _ *fleet.Connection, _ fleet.AllocationID, ref string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deallocated = append(b.deallocated, ref)
	return nil
}

func TestManager_Allocate_should_free_server_when_row_was_released_during_backend_call(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	fleetStore := fleet.NewPostgresFleetStore(pool, nil)
	backend := &gatedBackend{fakeBackend: fakeBackend{name: "plugin:agones"}, gate: make(chan struct{})}
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleetStore, backend, fleet.ManagerOptions{Grants: testgrants.Allow{}})
	tmpl, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID,
		Name:      "doomerang",
		Backend:   "plugin:agones",
		Config:    map[string]string{"fleet_name": "doomerang"},
	}, actor)
	require.NoError(t, err)

	allocateErr := make(chan error, 1)
	go func() {
		_, err := mgr.Allocate(ctx, fleet.AllocationRequest{
			TenantID: tenantID, ProjectID: projectID, FleetID: tmpl.ID, Region: "local", Capacity: 1,
		})
		allocateErr <- err
	}()
	pending := stalePendingRow(t, pool, mgr, ctx, projectID)
	require.NoError(t, mgr.Deallocate(ctx, pending.ID))

	close(backend.gate)
	err = <-allocateErr

	require.Error(t, err)
	persisted, err := mgr.Get(ctx, pending.ID)
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusShutdown, persisted.Status)
	assert.Contains(t, backend.deallocated, "fake-ref-1", "the server the late call created must be freed")
}

// stalePendingRow waits for the pending row of a start and makes it older
// than any live start, as a row of a host that stopped during the start.
func stalePendingRow(t *testing.T, pool *db.Pool, mgr *fleet.Manager, ctx context.Context, projectID int64) *fleet.Allocation {
	t.Helper()
	var pending *fleet.Allocation
	require.Eventually(t, func() bool {
		rows, _, err := mgr.List(ctx, projectID, false, 1, 0)
		if err != nil || len(rows) == 0 {
			return false
		}
		pending = rows[0]
		return true
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE game_server_allocations SET requested_at = now() - interval '1 hour' WHERE id = $1`, int64(pending.ID))
		return err
	}))
	return pending
}

// failingStopBackend is a gatedBackend whose stop of a server with a
// reference fails.
type failingStopBackend struct{ *gatedBackend }

func (b failingStopBackend) Deallocate(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, ref string) error {
	if ref != "" {
		return errors.New("the cluster is down")
	}
	return b.gatedBackend.Deallocate(ctx, conn, id, ref)
}

// A start that answers after its row was ended, and whose server then cannot
// be stopped, brings the row back live with the reference: the cleanup job
// stops the server of a live row only.
func TestManager_Allocate_should_bring_back_the_row_when_the_late_server_cannot_be_stopped(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	backend := failingStopBackend{&gatedBackend{fakeBackend: fakeBackend{name: "plugin:agones"}, gate: make(chan struct{})}}
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleet.NewPostgresFleetStore(pool, nil), backend, fleet.ManagerOptions{Grants: testgrants.Allow{}})
	tmpl, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "late", Backend: "plugin:agones", Config: map[string]string{"fleet_name": "late"},
	}, actor)
	require.NoError(t, err)
	allocateErr := make(chan error, 1)
	go func() {
		_, err := mgr.Allocate(ctx, fleet.AllocationRequest{TenantID: tenantID, ProjectID: projectID, FleetID: tmpl.ID, Region: "local", Capacity: 1})
		allocateErr <- err
	}()
	pending := stalePendingRow(t, pool, mgr, ctx, projectID)
	require.NoError(t, mgr.Deallocate(ctx, pending.ID))

	close(backend.gate)
	require.Error(t, <-allocateErr)

	var status, ref string
	var live bool
	require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status::text, backend_ref, released_at IS NULL FROM game_server_allocations WHERE id = $1`, int64(pending.ID)).Scan(&status, &ref, &live)
	}))
	assert.Equal(t, []any{"failed", "fake-ref-1", true}, []any{status, ref, live})
}

// The writes of a failed start keep a row released, except a row that was
// ended with no reference while a server of the start can still run.
func TestPostgresStore_should_bring_back_only_a_row_ended_with_no_reference(t *testing.T) {
	cases := map[string]struct {
		ready   bool
		write   func(ctx context.Context, s *fleet.PostgresStore, id fleet.AllocationID) error
		wantErr error
		want    []any
	}{
		"failed start that may run": {
			write: func(ctx context.Context, s *fleet.PostgresStore, id fleet.AllocationID) error {
				return s.MarkFailed(ctx, id, "ref-late", true)
			},
			want: []any{"failed", "ref-late", true},
		},
		"failed start that cannot run": {
			write: func(ctx context.Context, s *fleet.PostgresStore, id fleet.AllocationID) error {
				return s.MarkFailed(ctx, id, "", false)
			},
			want: []any{"shutdown", "", false},
		},
		"start that did not use its connection": {
			write: func(ctx context.Context, s *fleet.PostgresStore, id fleet.AllocationID) error {
				return s.MarkNotUsed(ctx, id, "ref-other")
			},
			want: []any{"failed", "ref-other", true},
		},
		"row that ended with a reference": {
			ready: true,
			write: func(ctx context.Context, s *fleet.PostgresStore, id fleet.AllocationID) error {
				return s.MarkFailed(ctx, id, "ref-late", true)
			},
			wantErr: fleet.ErrRowNotLive,
			want:    []any{"shutdown", "ns/gs-1", false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pool, tenantID, projectID := startMigratedDB(t)
			ctx := db.WithTenant(context.Background(), tenantID)
			store := fleet.NewPostgresStore(pool)
			tmpl, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
				ProjectID: projectID, Name: "ended", Backend: "plugin:agones", Config: map[string]string{"fleet_name": "gs"},
			}, actor)
			require.NoError(t, err)
			id, _, err := store.InsertPending(ctx, fleet.AllocationRequest{TenantID: tenantID, ProjectID: projectID, FleetID: tmpl.ID, Region: "local"}, "plugin:agones", nil)
			require.NoError(t, err)
			if tc.ready {
				require.NoError(t, store.MarkReady(ctx, id, "ns/gs-1", "203.0.113.1:7777"))
				released, err := store.Release(ctx, id)
				require.True(t, released)
				require.NoError(t, err)
			} else {
				released, err := store.ReleasePendingWithoutRef(ctx, id)
				require.True(t, released)
				require.NoError(t, err)
			}

			err = tc.write(ctx, store, id)

			var status, ref string
			var live bool
			require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT status::text, backend_ref, released_at IS NULL FROM game_server_allocations WHERE id = $1`, int64(id)).Scan(&status, &ref, &live)
			}))
			assert.Equal(t, []any{true, tc.want}, []any{errors.Is(err, tc.wantErr), []any{status, ref, live}})
		})
	}
}

func TestManager_Allocate_should_refuse_a_deleted_fleet(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleet.NewPostgresFleetStore(pool, nil), fakeBackend{name: "plugin:agones"}, fleet.ManagerOptions{
		Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{},
	})
	tmpl, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "doomerang", Backend: "plugin:agones", Config: map[string]string{"fleet_name": "doomerang"},
	}, actor)
	require.NoError(t, err)
	require.NoError(t, fleet.NewPostgresFleetStore(pool, nil).DeleteFleet(ctx, tenantID, projectID, tmpl.ID, actor))

	_, err = mgr.Allocate(ctx, fleet.AllocationRequest{TenantID: tenantID, ProjectID: projectID, FleetID: tmpl.ID, Region: "local", Capacity: 1})

	assert.ErrorIs(t, err, fleet.ErrFleetNotFound)
}

func TestManager_should_roll_back_the_ready_change_when_the_commit_hook_fails(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleet.NewPostgresFleetStore(pool, nil), fakeBackend{name: "plugin:agones"}, fleet.ManagerOptions{
		Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{},
	})
	tmpl, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "hooked", Backend: "plugin:agones", Config: map[string]string{"fleet_name": "hooked"},
	}, actor)
	require.NoError(t, err)
	hooked := fleet.WithCommitHook(ctx, func(context.Context, pgx.Tx, fleet.AllocationID) error { return errors.New("audit failed") })

	_, err = mgr.Allocate(hooked, fleet.AllocationRequest{TenantID: tenantID, ProjectID: projectID, FleetID: tmpl.ID, Region: "local", Capacity: 1})

	rows, _, lerr := mgr.List(ctx, projectID, true, 10, 0)
	require.NoError(t, lerr)
	assert.Equal(t, []any{true, 1, fleet.StatusFailed}, []any{err != nil, len(rows), rows[0].Status})
}

// ReleasePendingWithoutRef releases a row only while it is pending with no
// backend ref. A row that MarkReady already changed stays as it is.
func TestPostgresStore_ReleasePendingWithoutRef(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	store := fleet.NewPostgresStore(pool)
	tmpl, err := fleet.NewPostgresFleetStore(pool, nil).CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "release", Backend: "plugin:agones", Config: map[string]string{"fleet_name": "gs"},
	}, actor)
	require.NoError(t, err)
	req := fleet.AllocationRequest{TenantID: tenantID, ProjectID: projectID, FleetID: tmpl.ID, Region: "local"}
	pending, _, err := store.InsertPending(ctx, req, "plugin:agones", nil)
	require.NoError(t, err)
	ready, _, err := store.InsertPending(ctx, req, "plugin:agones", nil)
	require.NoError(t, err)
	require.NoError(t, store.MarkReady(ctx, ready, "ns/gs-1", "203.0.113.1:7777"))

	releasedPending, errPending := store.ReleasePendingWithoutRef(ctx, pending)
	releasedReady, errReady := store.ReleasePendingWithoutRef(ctx, ready)

	p, err := store.Get(ctx, pending)
	require.NoError(t, err)
	r, err := store.Get(ctx, ready)
	require.NoError(t, err)
	assert.Equal(t, []any{true, nil, fleet.StatusShutdown, false, nil, fleet.StatusReady},
		[]any{releasedPending, errPending, p.Status, releasedReady, errReady, r.Status})
}

// fullBackend has no free server.
type fullBackend struct{ fakeBackend }

func (fullBackend) Allocate(context.Context, *fleet.Connection, fleet.AllocationRequest) (*fleet.Allocation, error) {
	return nil, fleet.ErrCapacity
}

func TestAllocateServer_should_leave_no_row_and_no_audit_line_when_the_fleet_is_full(t *testing.T) {
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	fleets := fleet.NewPostgresFleetStore(pool, nil)
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleets, fullBackend{fakeBackend{name: "plugin:agones"}}, fleet.ManagerOptions{Grants: testgrants.Allow{}})
	tmpl, err := fleets.CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "full", Backend: "plugin:agones", Config: map[string]string{"fleet_name": "full"},
	}, actor)
	require.NoError(t, err)

	_, err = fleet.AllocateServer(ctx, mgr, tenantID, fleet.ServerAllocate{Fleet: tmpl, Region: "local", Capacity: 1}, actor)

	require.ErrorIs(t, err, fleet.ErrCapacity)
	var rows, events, audits int
	require.NoError(t, pool.Q(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM game_server_allocations),
			(SELECT count(*) FROM fleet_allocation_events),
			(SELECT count(*) FROM audit_log WHERE action LIKE 'fleet.allocate%')`).Scan(&rows, &events, &audits)
	}))
	assert.Equal(t, []int{0, 0, 0}, []int{rows, events, audits})
}

// endingBackend ends the access of the caller while the server starts, and
// while it stops.
type endingBackend struct {
	fakeBackend
	ended atomic.Bool
}

func (b *endingBackend) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	b.ended.Store(true)
	return b.fakeBackend.Allocate(ctx, conn, req)
}

func (b *endingBackend) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	b.ended.Store(true)
	return nil
}

// startedServer allocates a server for a caller whose access ends during the
// start. It returns a context whose checks use the state of the backend.
func startedServer(t *testing.T) (*fleet.Manager, *endingBackend, context.Context, *fleet.Allocation) {
	t.Helper()
	pool, tenantID, projectID := startMigratedDB(t)
	ctx := db.WithTenant(context.Background(), tenantID)
	backend := &endingBackend{fakeBackend: fakeBackend{name: "plugin:agones"}}
	checked := db.WithTxCheck(ctx, func(context.Context, pgx.Tx) error {
		if backend.ended.Load() {
			return db.ErrAccessEnded
		}
		return nil
	})
	fleets := fleet.NewPostgresFleetStore(pool, nil)
	mgr := fleet.NewManager(fleet.NewPostgresStore(pool), fleets, backend, fleet.ManagerOptions{Clock: func(int) time.Duration { return 0 }, Grants: testgrants.Allow{}})
	tmpl, err := fleets.CreateFleet(ctx, tenantID, fleet.FleetCreate{
		ProjectID: projectID, Name: "ending", Backend: "plugin:agones", Config: map[string]string{"fleet_name": "ending"},
	}, actor)
	require.NoError(t, err)
	alloc, err := fleet.AllocateServer(checked, mgr, tenantID, fleet.ServerAllocate{Fleet: tmpl, Region: "local", Capacity: 1}, actor)
	require.NoError(t, err)
	return mgr, backend, checked, alloc
}

func TestAllocateServer_should_record_the_server_when_the_access_of_the_caller_ends_during_the_start(t *testing.T) {
	mgr, _, _, alloc := startedServer(t)

	persisted, err := mgr.Get(db.WithTenant(context.Background(), alloc.TenantID), alloc.ID)

	require.NoError(t, err)
	assert.Equal(t, fleet.StatusReady, persisted.Status)
}

func TestDeallocateServer_should_release_the_row_when_the_access_of_the_caller_ends_during_the_stop(t *testing.T) {
	mgr, backend, checked, alloc := startedServer(t)
	backend.ended.Store(false)

	_, err := fleet.DeallocateServer(checked, mgr, alloc.TenantID, alloc.ProjectID, alloc.ID, actor)

	require.NoError(t, err)
	persisted, err := mgr.Get(db.WithTenant(context.Background(), alloc.TenantID), alloc.ID)
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusShutdown, persisted.Status)
}
