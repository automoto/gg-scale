package fleet_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

// A plugin call under a call of the cleanup job gets the shorter job limit,
// not the call timeout of the connection, and the job sees that a plugin
// call started.
func TestWithJobCall_should_limit_each_plugin_call_and_report_that_one_started(t *testing.T) {
	w := newConnWorld()
	w.opts.ConnectionCallTimeout = 30 * time.Second
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	var limit time.Duration
	w.backend.onStop = func(ctx context.Context) {
		deadline, _ := ctx.Deadline()
		limit = time.Until(deadline)
	}
	ctx, started := fleet.WithJobCall(t.Context(), time.Second)

	require.NoError(t, mgr.Deallocate(ctx, id))

	assert.Equal(t, []bool{true, true}, []bool{started(), limit > 0 && limit <= time.Second}, limit)
}

func TestWithJobCall_should_report_no_plugin_call_for_a_row_with_nothing_to_stop(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.store.allocations[id].Status = fleet.StatusShutdown
	ctx, started := fleet.WithJobCall(t.Context(), time.Second)

	require.NoError(t, mgr.Deallocate(ctx, id))

	assert.False(t, started())
}

// A request handler learns whether a plugin call started, with no change of
// the call timeout of the connection.
func TestWatchPluginCall_should_report_a_plugin_call_and_keep_the_call_timeout(t *testing.T) {
	w := newConnWorld()
	w.opts.ConnectionCallTimeout = 30 * time.Second
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	var limit time.Duration
	w.backend.onStop = func(ctx context.Context) {
		deadline, _ := ctx.Deadline()
		limit = time.Until(deadline)
	}
	ctx, started := fleet.WatchPluginCall(t.Context())

	require.NoError(t, mgr.Deallocate(ctx, id))

	assert.Equal(t, []bool{true, true}, []bool{started(), limit > 20*time.Second}, limit)
}

func TestWatchPluginCall_should_report_no_plugin_call_when_none_started(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.store.allocations[id].Status = fleet.StatusShutdown
	ctx, started := fleet.WatchPluginCall(t.Context())

	require.NoError(t, mgr.Deallocate(ctx, id))

	assert.False(t, started())
}

// One predicate decides for the job and for the operator release whether a
// stop reached the plugin and failed.
func TestPluginCallFailed(t *testing.T) {
	tests := map[string]struct {
		err  error
		want bool
	}{
		"nil":                      {nil, false},
		"plugin error":             {fleet.ErrConnectionPlugin, true},
		"cluster does not answer":  {fleet.ErrConnectionUnreachable, true},
		"call timeout":             {fmt.Errorf("fleet: backend deallocate: %w", context.DeadlineExceeded), true},
		"timeout class":            {fleet.ErrConnectionTimeout, true},
		"answer without the conn":  {fleet.ErrConnectionNotUsed, true},
		"address refused":          {fleet.ErrConnectionAddressRefused, true},
		"server gone":              {fleet.ErrNotFound, false},
		"no label search":          {fleet.ErrUnsupported, false},
		"wait for a call slot":     {fmt.Errorf("%w: %w", fleet.ErrConnectionBusy, context.DeadlineExceeded), false},
		"start in progress":        {fmt.Errorf("%w: allocation 1", fleet.ErrStartInProgress), false},
		"stop refused":             {fmt.Errorf("%w: allocation 1", fleet.ErrConnectionPluginChanged), false},
		"connection deleted":       {fmt.Errorf("%w: allocation 1", fleet.ErrStopConnectionDeleted), false},
		"credentials do not open":  {fleet.ErrCredentialsNotOpened, false},
		"config does not open":     {fleet.ErrConfigNotOpened, false},
		"plugin not allowed":       {fleet.ErrPluginNotAllowed, false},
		"plugin too old":           {fleet.ErrPluginTooOld, false},
		"secret missing":           {fleet.ErrConnectionSecretMissing, false},
		"plugin: field type":       {fleetplugin.ErrFieldTypeChanged, false},
		"plugin: required secret":  {fleetplugin.ErrMissingSecret, false},
		"database error":           {errors.New("conn closed"), false},
		"caller canceled the call": {context.Canceled, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, fleet.PluginCallFailed(tt.err))
		})
	}
}

// A stop that reached the plugin and that the end of the caller cut is a
// failed stop: the plugin did not stop the server in time.
func TestStopFailedAtPlugin_should_be_true_for_a_stop_that_the_end_of_the_caller_cut(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.backend.onStop = func(ctx context.Context) { <-ctx.Done() }
	w.backend.stopErr = errors.New("the transport closed") // no error class of its own
	part, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	ctx, _ := fleet.WithJobCall(part, time.Second)

	err := mgr.Deallocate(ctx, id)

	assert.True(t, fleet.StopFailedAtPlugin(ctx, err), "%v", err)
}

// A database step that times out after a stop that worked is no failed
// stop: the plugin stopped the server.
func TestStopFailedAtPlugin_should_be_false_for_a_database_timeout_after_a_stop_that_worked(t *testing.T) {
	w := newConnWorld()
	mgr := w.manager()
	id := startOnConnection(t, w, mgr, nil)
	w.store.releaseErr = fmt.Errorf("fleet: release: %w", context.DeadlineExceeded)
	ctx, _ := fleet.WithJobCall(t.Context(), time.Second)

	err := mgr.Deallocate(ctx, id)

	assert.Equal(t, []bool{true, false}, []bool{err != nil, fleet.StopFailedAtPlugin(ctx, err)})
}

func TestStopFailedAtPlugin_should_be_false_when_the_caller_has_ended(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.False(t, fleet.StopFailedAtPlugin(ctx, fleet.ErrConnectionPlugin))
}
