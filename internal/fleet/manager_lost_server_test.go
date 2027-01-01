package fleet_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// cluster starts a real server for each call, by reference, with its labels.
type cluster struct {
	*fakeBackend
	servers    map[string]string // reference -> resolution label
	lostUntil  int               // the answers of the calls up to this one are lost
	noCleaner  bool
	stopErr    error
	started    int
	listedOnly string // the cleanup by label looks in this namespace only
}

func newCluster() *cluster {
	return &cluster{fakeBackend: &fakeBackend{name: "fake"}, servers: map[string]string{}}
}

func (c *cluster) Allocate(_ context.Context, _ *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	c.started++
	ref := fmt.Sprintf("ns/gs-%d", c.started)
	c.servers[ref] = req.Labels["ggscale.dev/resolution-id"]
	if c.started <= c.lostUntil {
		return nil, errors.New("connection reset")
	}
	return &fleet.Allocation{BackendRef: ref, Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
}

func (c *cluster) Deallocate(_ context.Context, _ *fleet.Connection, _ fleet.AllocationID, ref string) error {
	if c.stopErr != nil {
		return c.stopErr
	}
	delete(c.servers, ref)
	return nil
}

func (c *cluster) CleanupResolution(_ context.Context, _ *fleet.Connection, _ int64, id string, _ map[string]string) error {
	if c.noCleaner {
		return fleet.ErrUnsupported
	}
	if c.stopErr != nil {
		return c.stopErr
	}
	if c.listedOnly != "" {
		return nil
	}
	maps.DeleteFunc(c.servers, func(_, label string) bool { return label == id })
	return nil
}

func matchReq(id string) fleet.AllocationRequest {
	req := sampleReq()
	req.Labels = map[string]string{"ggscale.dev/resolution-id": id}
	return req
}

func (c *cluster) running() []string { return slices.Sorted(maps.Keys(c.servers)) }

func TestManager_Allocate_with_lost_answers(t *testing.T) {
	for name, tc := range map[string]struct {
		lost      int
		noCleaner bool
		running   []string
		started   int
		wantErr   bool
	}{
		"should leave only the server that it returns":       {1, false, []string{"ns/gs-2"}, 2, false},
		"should leave no server when each try fails":         {9, false, nil, 3, true},
		"should not try again when it cannot find the first": {9, true, []string{"ns/gs-1"}, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			backend := newCluster()
			backend.lostUntil, backend.noCleaner = tc.lost, tc.noCleaner
			mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Retries: 2, Clock: zeroClock})

			_, err := mgr.Allocate(t.Context(), sampleReq())

			assert.Equal(t, []any{tc.running, tc.started, tc.wantErr}, []any{backend.running(), backend.started, err != nil})
		})
	}
}

func TestManager_Deallocate_should_stop_a_manual_server_whose_answer_was_lost(t *testing.T) {
	backend := newCluster()
	backend.lostUntil, backend.stopErr = 9, errors.New("cluster down")
	store := newFakeStore()
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	_, err := mgr.Allocate(t.Context(), sampleReq())
	require.Error(t, err)
	require.NotEmpty(t, backend.running())
	backend.stopErr = nil

	require.NoError(t, mgr.Deallocate(t.Context(), 1))

	assert.Empty(t, backend.running())
}

func TestManager_Deallocate_should_stop_the_server_that_a_failed_cleanup_left(t *testing.T) {
	backend := newCluster()
	backend.noCleaner, backend.stopErr = true, errors.New("cluster down")
	store := newFakeStore()
	store.markReadyErr = errors.New("database unavailable")
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	_, err := mgr.Allocate(t.Context(), sampleReq())
	require.Error(t, err)
	backend.stopErr = nil

	require.NoError(t, mgr.Deallocate(t.Context(), 1))

	assert.Empty(t, backend.running())
}

// The label search looks in the namespace that the fleet has now.
func TestManager_Deallocate_should_also_stop_the_server_by_its_reference(t *testing.T) {
	backend := newCluster()
	mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	a, err := mgr.Allocate(t.Context(), matchReq("mm_1"))
	require.NoError(t, err)
	backend.listedOnly = "other"

	require.NoError(t, mgr.Deallocate(t.Context(), a.ID))

	assert.Empty(t, backend.running())
}

func TestManager_Deallocate_should_keep_the_row_of_a_server_of_another_backend(t *testing.T) {
	store := newFakeStore()
	fleets := newFakeFleetStoreSeed("fake")
	a, err := fleet.NewManager(store, fleets, newCluster(), fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock}).Allocate(t.Context(), sampleReq())
	require.NoError(t, err)
	other := fleet.NewManager(store, fleets, &fakeBackend{name: "other"}, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})

	err = other.Deallocate(t.Context(), a.ID)

	got, getErr := store.Get(t.Context(), a.ID)
	require.NoError(t, getErr)
	assert.ErrorIs(t, err, fleet.ErrStartedByOtherBackend)
	assert.Equal(t, fleet.StatusReady, got.Status)
}

func TestManager_Deallocate_should_end_the_row_when_the_cleanup_finds_no_server(t *testing.T) {
	store := newFakeStore()
	backend := newCluster()
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	a, err := mgr.Allocate(t.Context(), matchReq("mm_1"))
	require.NoError(t, err)
	backend.stopErr = fleet.ErrNotFound

	require.NoError(t, mgr.Deallocate(t.Context(), a.ID))

	got, err := store.Get(t.Context(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusShutdown, got.Status)
}

func TestManager_Allocate_should_refuse_a_server_that_is_not_ready(t *testing.T) {
	for _, status := range []fleet.Status{fleet.StatusPending, fleet.StatusAllocating, fleet.StatusDraining} {
		t.Run(status.String(), func(t *testing.T) {
			backend := &fakeBackend{name: "fake", allocateImpl: func(int) (*fleet.Allocation, error) {
				return &fleet.Allocation{BackendRef: "r", Address: "10.0.0.1:1", Status: status}, nil
			}}
			mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})

			_, err := mgr.Allocate(t.Context(), sampleReq())

			require.Error(t, err)
			assert.Equal(t, []string{"r"}, backend.deallocateRefs)
		})
	}
}

func TestManager_Allocate_should_refuse_a_match_server_above_the_project_limit(t *testing.T) {
	backend := newCluster()
	mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Grants: &fakeGrants{}, MaxLiveAllocations: 1, Clock: zeroClock})
	_, err := mgr.Allocate(t.Context(), matchReq("mm_1"))
	require.NoError(t, err)

	_, err = mgr.Allocate(t.Context(), matchReq("mm_2"))

	require.ErrorIs(t, err, fleet.ErrLiveAllocationLimit)
	assert.Equal(t, 1, backend.started)
}

type searchFails struct{ *cluster }

func (searchFails) CleanupResolution(context.Context, *fleet.Connection, int64, string, map[string]string) error {
	return errors.New("agones: project isolation needs the project id of the allocation")
}

func TestManager_Deallocate_should_stop_a_known_server_when_the_label_search_fails(t *testing.T) {
	c := newCluster()
	mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed("fake"), searchFails{c}, fleet.ManagerOptions{Grants: &fakeGrants{}, Clock: zeroClock})
	a, err := mgr.Allocate(t.Context(), sampleReq())
	require.NoError(t, err)

	err = mgr.Deallocate(t.Context(), a.ID)

	require.Error(t, err, "the row must stay for the next run")
	assert.Empty(t, c.running())
}
