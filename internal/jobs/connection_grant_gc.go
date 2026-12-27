package jobs

import (
	"context"
	"log/slog"

	"github.com/riverqueue/river"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/ratelimit"
)

// ConnectionGrantGCKind is the River job kind for expired regional
// connection-cap grants.
const ConnectionGrantGCKind = "connection_grant_gc"

// ConnectionGrantGCArgs is the argument-less periodic GC job.
type ConnectionGrantGCArgs struct{}

// Kind implements river.JobArgs.
func (ConnectionGrantGCArgs) Kind() string { return ConnectionGrantGCKind }

// ConnectionGrantGCWorker removes grants left behind by stopped processes.
type ConnectionGrantGCWorker struct {
	river.WorkerDefaults[ConnectionGrantGCArgs]
	pool *db.Pool
}

// NewConnectionGrantGCWorker returns a worker bound to the app pool.
func NewConnectionGrantGCWorker(pool *db.Pool) *ConnectionGrantGCWorker {
	return &ConnectionGrantGCWorker{pool: pool}
}

// Work implements river.Worker.
func (w *ConnectionGrantGCWorker) Work(ctx context.Context, _ *river.Job[ConnectionGrantGCArgs]) error {
	return SweepExpiredConnectionGrants(ctx, w.pool)
}

// SweepExpiredConnectionGrants removes expired rows across all tenants and
// regions. Admission ignores them already, so this is safe to retry.
func SweepExpiredConnectionGrants(ctx context.Context, pool *db.Pool) error {
	swept, err := ratelimit.SweepExpiredConnectionGrants(ctx, pool)
	if swept > 0 {
		slog.InfoContext(ctx, "connection grant GC", "tenant_regions", swept)
	}
	return err
}
