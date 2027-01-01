package fleet_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

func readyAnswer(int) (*fleet.Allocation, error) {
	return &fleet.Allocation{BackendRef: "ref-1", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
}

func TestManager_Allocate_should_refuse_an_answer_with_no_usable_server(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  *fleet.Allocation
		stopped []string
	}{
		"empty answer":  {nil, nil},
		"failed server": {&fleet.Allocation{BackendRef: "r", Address: "10.0.0.1:1", Status: fleet.StatusFailed}, []string{"r"}},
		"no address":    {&fleet.Allocation{BackendRef: "r", Status: fleet.StatusReady}, []string{"r"}},
	} {
		t.Run(name, func(t *testing.T) {
			backend := &fakeBackend{name: "fake", allocateImpl: func(int) (*fleet.Allocation, error) { return tc.answer, nil }}
			mgr := fleet.NewManager(newFakeStore(), newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Clock: zeroClock})

			_, err := mgr.Allocate(context.Background(), sampleReq())

			require.Error(t, err)
			assert.Equal(t, tc.stopped, backend.deallocateRefs)
		})
	}
}

func TestManager_Allocate_should_mark_the_row_failed_when_the_caller_has_left(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &contextStore{fakeStore: newFakeStore()}
	backend := &fakeBackend{name: "fake", allocateImpl: func(int) (*fleet.Allocation, error) {
		cancel()
		return nil, context.Canceled
	}}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Clock: zeroClock})

	_, err := mgr.Allocate(ctx, sampleReq())

	require.Error(t, err)
	got, err := store.Get(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusFailed, got.Status)
}

// contextStore refuses a write when the context has ended, as Postgres does.
type contextStore struct{ *fakeStore }

func (s *contextStore) MarkFailed(ctx context.Context, id fleet.AllocationID, ref string, mayRun bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.fakeStore.MarkFailed(ctx, id, ref, mayRun)
}

func TestManager_Deallocate_should_release_the_row_when_the_server_is_already_gone(t *testing.T) {
	store := newFakeStore()
	backend := &fakeBackend{name: "fake", allocateImpl: readyAnswer}
	mgr := fleet.NewManager(store, newFakeFleetStoreSeed("fake"), backend, fleet.ManagerOptions{Clock: zeroClock})
	a, err := mgr.Allocate(context.Background(), sampleReq())
	require.NoError(t, err)
	backend.deallocateImpl = func(context.Context, fleet.AllocationID, string) error {
		return errors.Join(errors.New("plugin"), fleet.ErrNotFound)
	}

	require.NoError(t, mgr.Deallocate(context.Background(), a.ID))

	got, err := store.Get(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, fleet.StatusShutdown, got.Status)
}

// The cleanup job of the platform default uses this on a list answer too.
func TestAcceptedServers_should_drop_a_server_with_a_bad_reference(t *testing.T) {
	in := []fleet.RunningServer{{BackendRef: "ref-1"}, {BackendRef: "ref\x1b[2J"}, {BackendRef: string(make([]byte, 1025))}}

	assert.Equal(t, []fleet.RunningServer{{BackendRef: "ref-1"}}, fleet.AcceptedServers(in))
}
