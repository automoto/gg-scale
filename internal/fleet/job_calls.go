package fleet

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// jobCall is what the fleet cleanup job puts in the context of one of its
// calls: the time limit of each plugin call made under it, and the count of
// the plugin calls that started under it.
type jobCall struct {
	timeout time.Duration
	started atomic.Int32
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

func jobCallOf(ctx context.Context) *jobCall {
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

// NotePluginCall counts a plugin call that starts under ctx, for a caller
// that calls a plugin with no Manager, such as a test of the job.
func NotePluginCall(ctx context.Context) { notePluginCall(ctx) }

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

// StopFailedAtPlugin reports a stop that reached the plugin and failed or
// timed out, while ctx of the caller is live. The fleet cleanup job counts
// these stops on the row (stop_failures), and the operator release takes a
// row only when its own last stop is one too. The end of the caller is no
// failure of the stop.
func StopFailedAtPlugin(ctx context.Context, err error) bool {
	return ctx.Err() == nil && PluginCallFailed(err)
}
