package fleet

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// jobCall is what the fleet cleanup job (or the operator release) puts in
// the context of one of its calls: the time limit of each plugin call made
// under it, the count of the plugin calls that started under it, whether one
// of them failed, and whether a lookup of a stored address failed.
type jobCall struct {
	timeout      time.Duration
	started      atomic.Int32
	failed       atomic.Bool
	lookupFailed atomic.Bool
}

type jobCallKey struct{}

// WithJobCall returns ctx for one call of the fleet cleanup job. Each plugin
// call under it gets at most timeout (zero: no limit of its own), after the
// wait for a call slot of the connection. The returned function reports
// whether a plugin call started under ctx, so the job can tell a call that
// reached the plugin from one that ended before it (a row with nothing to
// stop, a refusal of this host, a busy connection).
func WithJobCall(ctx context.Context, timeout time.Duration) (context.Context, func() bool) {
	jc := &jobCall{timeout: timeout}
	return context.WithValue(ctx, jobCallKey{}, jc), func() bool { return jc.started.Load() > 0 }
}

// WatchPluginCall returns ctx for a request handler that must tell a plugin
// error from an error before the plugin (a request error): the returned
// function reports whether a plugin call started under ctx. It changes no
// time limit of a call.
func WatchPluginCall(ctx context.Context) (context.Context, func() bool) {
	return WithJobCall(ctx, 0)
}

func jobCallOf(ctx context.Context) *jobCall {
	if ctx == nil {
		return nil
	}
	jc, _ := ctx.Value(jobCallKey{}).(*jobCall)
	return jc
}

// pluginCallTimeout returns the time limit of one plugin call under ctx:
// the smaller of base and the limit of a job call. Zero means no limit.
func pluginCallTimeout(ctx context.Context, base time.Duration) time.Duration {
	jc := jobCallOf(ctx)
	if jc == nil || jc.timeout <= 0 {
		return base
	}
	if base <= 0 {
		return jc.timeout
	}
	return min(base, jc.timeout)
}

// notePluginCall counts a plugin call that starts under ctx.
func notePluginCall(ctx context.Context) {
	if jc := jobCallOf(ctx); jc != nil {
		jc.started.Add(1)
	}
}

// PluginCallNoter is a backend that notes each request that it sends to the
// plugin process by itself (NotePluginCall), just before the request. The
// plugin client and the supervisor are one: a call that they refuse on the
// host (no live plugin, a plugin too old, a field list that changed, a
// missing secret) is then no plugin call. The manager notes the calls of any
// other backend.
type PluginCallNoter interface {
	NotesPluginCalls()
}

// notePluginCallOf counts a plugin call of backend under ctx, unless the
// backend notes its own calls.
func notePluginCallOf(ctx context.Context, backend any) {
	if _, ok := backend.(PluginCallNoter); ok {
		return
	}
	notePluginCall(ctx)
}

// noted runs one call of backend and records it under ctx: its start, and
// its end (notePluginEnd) only when a request went to the plugin. A refusal
// on the host, also one during which ctx ends, is no failed plugin call.
func noted(ctx context.Context, backend any, call func(ctx context.Context) error) error {
	before := startedCalls(ctx)
	notePluginCallOf(ctx, backend)
	err := call(ctx)
	if startedCalls(ctx) > before {
		notePluginEnd(ctx, err)
	}
	return err
}

// startedCalls is the count of the plugin calls that started under ctx.
func startedCalls(ctx context.Context) int32 {
	if jc := jobCallOf(ctx); jc != nil {
		return jc.started.Load()
	}
	return 0
}

// notePluginEnd records the end of a plugin call under ctx, the context of
// the call: a failure when it returned a failure of the call, or when ctx
// ended first (its call timeout, or the end of the caller, cut it). An
// answer (ErrNotFound, ErrUnsupported) is no failure.
func notePluginEnd(ctx context.Context, err error) {
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnsupported) {
		return
	}
	if PluginCallFailed(err) || ctx.Err() != nil {
		notePluginFailure(ctx)
	}
}

// notePluginFailure records a failed plugin call under ctx.
func notePluginFailure(ctx context.Context) {
	if jc := jobCallOf(ctx); jc != nil {
		jc.failed.Store(true)
	}
}

// NotePluginCall counts a plugin call that starts under ctx, for a caller
// that calls a plugin with no Manager, such as a test of the job.
func NotePluginCall(ctx context.Context) { notePluginCall(ctx) }

// NotePluginFailure records a failed plugin call under ctx, for a caller
// that calls a plugin with no Manager, such as a test of the job.
func NotePluginFailure(ctx context.Context) { notePluginFailure(ctx) }

// noteLookupFailure records under ctx that the lookup of a stored address
// failed or was cut. It is no plugin call and no failed plugin call.
func noteLookupFailure(ctx context.Context) {
	if jc := jobCallOf(ctx); jc != nil {
		jc.lookupFailed.Store(true)
	}
}

// NoteLookupFailure records a failed lookup under ctx, for a test of the job.
func NoteLookupFailure(ctx context.Context) { noteLookupFailure(ctx) }

// JobLookupFailed reports whether the lookup of a stored address under ctx,
// a context of WithJobCall, failed or was cut. The probe part of the job
// counts it as a failure of the probe; the stop and reconcile parts never
// set it.
func JobLookupFailed(ctx context.Context) bool {
	jc := jobCallOf(ctx)
	return jc != nil && jc.lookupFailed.Load()
}

// JobPluginCallFailed reports whether a plugin call under ctx, a context of
// WithJobCall, failed, timed out or was cut by the end of its context. A
// database step before or after the plugin call never sets it, and it is
// false when no plugin call started under ctx.
func JobPluginCallFailed(ctx context.Context) bool {
	jc := jobCallOf(ctx)
	return jc != nil && jc.started.Load() > 0 && jc.failed.Load()
}

// PluginCallFailed reports whether err is the error of a call that reached
// the plugin and failed or timed out: a connection error of the call, or
// its time limit. It is false for an answer (ErrNotFound, ErrUnsupported),
// the wait for a call slot (ErrConnectionBusy), a stop that this host
// refuses, a start in progress, a value that this host cannot open or send
// (ErrCredentialsNotOpened, ErrConfigNotOpened, ErrPluginNotAllowed,
// ErrPluginTooOld, ErrConnectionSecretMissing), and a database error.
func PluginCallFailed(err error) bool {
	if err == nil || errors.Is(err, ErrConnectionBusy) || errors.Is(err, ErrConnectionSecretMissing) {
		return false
	}
	var ce *ConnectionError
	return errors.As(err, &ce) || errors.Is(err, context.DeadlineExceeded)
}

// StopFailedAtPlugin reports a stop that returned err and whose plugin call
// failed, timed out, or was cut by the end of its context. callCtx is the
// context of WithJobCall that the stop ran under. A stop whose plugin call
// worked is no failed stop, also when a database step after it failed. The
// fleet cleanup job counts these stops on the row (stop_failures), and the
// operator release takes a row only when its own last stop is one too.
func StopFailedAtPlugin(callCtx context.Context, err error) bool {
	return err != nil && JobPluginCallFailed(callCtx)
}
