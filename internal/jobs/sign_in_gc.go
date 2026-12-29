package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/riverqueue/river"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// SignInGCKind is the River job kind for the sweep of ended sign-in rows.
const SignInGCKind = "sign_in_gc"

const (
	// endedSessionRetention is how long a session stays after its end.
	endedSessionRetention = 24 * time.Hour
	// codeAttemptRetention is how long an emailed code and the counts of wrong
	// codes stay. It is longer, because the row of an address holds the count
	// that protects the address.
	codeAttemptRetention = 7 * 24 * time.Hour
	// signInGCBatch limits the rows of one transaction.
	signInGCBatch = 5000
)

// SignInGCArgs is the (argument-less) periodic GC job.
type SignInGCArgs struct{}

// Kind implements river.JobArgs.
func (SignInGCArgs) Kind() string { return SignInGCKind }

// SignInGCWorker deletes ended sessions, emailed codes that nobody entered, and
// old counts of wrong codes. They hold the addresses of people.
type SignInGCWorker struct {
	river.WorkerDefaults[SignInGCArgs]
	pool *db.Pool
}

// NewSignInGCWorker returns a worker bound to the app pool.
func NewSignInGCWorker(pool *db.Pool) *SignInGCWorker {
	return &SignInGCWorker{pool: pool}
}

// Work implements river.Worker.
func (w *SignInGCWorker) Work(ctx context.Context, _ *river.Job[SignInGCArgs]) error {
	return SweepSignInRecords(ctx, w.pool)
}

// SweepSignInRecords deletes the rows in small transactions, so a run that ends
// early keeps its progress. An error in one tenant does not stop the others.
func SweepSignInRecords(ctx context.Context, pool *db.Pool) error {
	now := time.Now()
	sessionEnd := pgtype.Timestamptz{Time: now.Add(-endedSessionRetention), Valid: true}
	codeEnd := pgtype.Timestamptz{Time: now.Add(-codeAttemptRetention), Valid: true}

	var deleted int64
	var errs []error
	sweep := func(name string, run func(context.Context, func(pgx.Tx) error) error, del func(*sqlcgen.Queries) (int64, error)) {
		n, err := deleteInBatches(ctx, run, del)
		deleted += n
		if err != nil {
			errs = append(errs, fmt.Errorf("delete ended %s: %w", name, err))
		}
	}

	sweep("control panel sessions", pool.BootstrapQ, func(q *sqlcgen.Queries) (int64, error) {
		return q.DeleteEndedControlPanelSessions(ctx, sqlcgen.DeleteEndedControlPanelSessionsParams{EndedBefore: sessionEnd, RowLimit: signInGCBatch})
	})
	sweep("player account sessions", pool.BootstrapQ, func(q *sqlcgen.Queries) (int64, error) {
		return q.DeleteEndedPlayerAccountSessions(ctx, sqlcgen.DeleteEndedPlayerAccountSessionsParams{EndedBefore: sessionEnd, RowLimit: signInGCBatch})
	})
	sweep("code attempts of addresses", pool.BootstrapQ, func(q *sqlcgen.Queries) (int64, error) {
		return q.DeleteEndedPartyCodeIPAttempts(ctx, codeEnd)
	})

	tenants, err := shuffledTenantIDs(ctx, pool)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, id := range tenants {
		if ctx.Err() != nil {
			break
		}
		inTenant := func(_ context.Context, fn func(pgx.Tx) error) error { return pool.Q(db.WithTenant(ctx, id), fn) }
		sweep("sessions", inTenant, func(q *sqlcgen.Queries) (int64, error) {
			return q.DeleteEndedPlayerSessions(ctx, sqlcgen.DeleteEndedPlayerSessionsParams{EndedBefore: sessionEnd, RowLimit: signInGCBatch})
		})
		sweep("email codes and code attempts", inTenant, func(q *sqlcgen.Queries) (int64, error) {
			codes, err := q.DeleteEndedEmailChallenges(ctx, codeEnd)
			if err != nil {
				return 0, err
			}
			attempts, err := q.DeleteEndedPartyCodeAttempts(ctx, codeEnd)
			return codes + attempts, err
		})
	}
	if deleted > 0 {
		slog.InfoContext(ctx, "sign-in GC", "deleted", deleted)
	}
	return errors.Join(append(errs, ctx.Err())...)
}

// deleteInBatches runs del in one transaction each time, until a run deletes
// less than one batch.
func deleteInBatches(ctx context.Context, run func(context.Context, func(pgx.Tx) error) error, del func(*sqlcgen.Queries) (int64, error)) (int64, error) {
	var total int64
	for {
		var n int64
		if err := run(ctx, func(tx pgx.Tx) (err error) {
			n, err = del(sqlcgen.New(tx))
			return err
		}); err != nil {
			return total, err
		}
		total += n
		if n < signInGCBatch {
			return total, nil
		}
	}
}
