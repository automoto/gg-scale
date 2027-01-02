package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// A stop on the platform default runs a plugin call (the backend records a
// deallocate), so a watcher sees it, as for a stop on a connection.
func TestWatchPluginCall_should_report_a_stop_on_the_platform_default(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	alloc, err := mgr.Allocate(t.Context(), connReq(defaultFleetID))
	require.NoError(t, err)
	w.backend.mu.Lock()
	w.backend.calls = nil
	w.backend.mu.Unlock()
	ctx, started := fleet.WithJobCall(t.Context(), 0)

	require.NoError(t, mgr.Deallocate(ctx, alloc.ID))

	assert.Equal(t, []bool{true, true}, []bool{len(w.backend.recorded()) > 0, started()})
}

// hostRefusingBackend notes each request that it sends to the plugin
// itself, as the plugin client does, and refuses each stop on the host
// before any request.
type hostRefusingBackend struct{ *connBackend }

func (hostRefusingBackend) NotesPluginCalls() {}

func (hostRefusingBackend) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	return fleet.ErrPluginTooOld
}

// A refusal of the host is no plugin call: a watcher sees none.
func TestWatchPluginCall_should_not_report_a_stop_that_the_host_refuses(t *testing.T) {
	w := newConnWorld()
	alloc, err := w.manager().Allocate(t.Context(), connReq(connFleetID))
	require.NoError(t, err)
	w.opts.ProjectBackends = map[string]fleet.Backend{"plugin:agones": hostRefusingBackend{w.backend}}
	mgr := w.manager()
	ctx, started := fleet.WithJobCall(t.Context(), 0)

	err = mgr.Deallocate(ctx, alloc.ID)

	assert.Equal(t, []bool{true, false}, []bool{err != nil, started()})
}

// cancelThenRefuseBackend refuses each stop on the host, with no request to
// the plugin, at the moment its context ends (the end of a job part).
type cancelThenRefuseBackend struct {
	*connBackend
	cancel context.CancelFunc
}

func (cancelThenRefuseBackend) NotesPluginCalls() {}

func (b cancelThenRefuseBackend) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	b.cancel()
	return fleet.ErrPluginTooOld
}

// A host refusal is no plugin call, so it never counts as a failed stop at
// the plugin, also when the context ends during the refusal.
func TestStopFailedAtPlugin_should_not_count_a_host_refusal_when_the_context_ends(t *testing.T) {
	// Arrange
	w := newConnWorld()
	alloc, err := w.manager().Allocate(t.Context(), connReq(connFleetID))
	require.NoError(t, err)
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	w.opts.ProjectBackends = map[string]fleet.Backend{"plugin:agones": cancelThenRefuseBackend{w.backend, cancel}}
	mgr := w.manager()
	callCtx, started := fleet.WithJobCall(parent, 0)

	// Act
	err = mgr.Deallocate(callCtx, alloc.ID)

	// Assert
	assert.Equal(t, []bool{false, false}, []bool{started(), err != nil && fleet.JobPluginCallFailed(callCtx)})
}
