// Package db wraps pgxpool with a tenant-aware transaction helper. Q(ctx)
// is the load-bearing entry point: it reads tenant_id from context, opens a
// transaction, sets the `app.tenant_id` GUC via SET LOCAL so RLS policies
// in 0009_rls.up.sql can filter, and runs the caller's closure inside it.
//
// The tenant middleware (internal/tenant) is the only intended writer of
// the context value; sqlc-generated query code calls Q(ctx) and never
// touches the GUC directly.
package db

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// ErrNoTenant is returned when a code path that requires tenant scoping is
// invoked with a context that carries no tenant_id. RLS would reject the
// query downstream anyway; failing here gives a clearer error.
var ErrNoTenant = errors.New("db: no tenant in context")

// ErrAccessEnded is the answer of a transaction check (WithTxCheck) when the
// person lost the right after the request started.
var ErrAccessEnded = errors.New("db: the access of the caller ended")

type txCheckKey struct{}

// WithTxCheck returns a context whose transactions in Q and BootstrapQ run
// check first and stop with its error. A request checks a right before it
// reads its body, so without this the right can end before the write. Checks
// add up: an earlier one of ctx runs before the new one. Read-only pools skip
// it, because a check can take a lock.
func WithTxCheck(ctx context.Context, check func(context.Context, pgx.Tx) error) context.Context {
	before, ok := ctx.Value(txCheckKey{}).(func(context.Context, pgx.Tx) error)
	if !ok {
		return context.WithValue(ctx, txCheckKey{}, check)
	}
	return context.WithValue(ctx, txCheckKey{}, func(ctx context.Context, tx pgx.Tx) error {
		if err := before(ctx, tx); err != nil {
			return err
		}
		return check(ctx, tx)
	})
}

// WithoutTxCheck returns ctx with no check and no TxLimit. Use it for the
// writes that must follow a change outside the database, such as a server that
// was started: the change is there, also when the right ended since.
func WithoutTxCheck(ctx context.Context) context.Context {
	return context.WithValue(context.WithValue(ctx, txCheckKey{}, nil), txLimitKey{}, nil)
}

func runTxCheck(ctx context.Context, tx pgx.Tx) error {
	check, ok := ctx.Value(txCheckKey{}).(func(context.Context, pgx.Tx) error)
	if !ok {
		return nil
	}
	return check(ctx, tx)
}

type tenantKey struct{}
type projectKey struct{}

// WithTenant returns a derived context that carries tenantID. A zero value
// is treated as absent; TenantFromContext will return ErrNoTenant.
func WithTenant(ctx context.Context, tenantID int64) context.Context {
	return context.WithValue(ctx, tenantKey{}, tenantID)
}

// TenantFromContext extracts the tenant_id installed by WithTenant. Returns
// ErrNoTenant when the context has no tenant or carries a zero id.
func TenantFromContext(ctx context.Context) (int64, error) {
	v, ok := ctx.Value(tenantKey{}).(int64)
	if !ok || v == 0 {
		return 0, ErrNoTenant
	}
	return v, nil
}

// WithProject returns a derived context carrying projectID. Project context
// is optional — many tenant-scoped routes don't require it.
func WithProject(ctx context.Context, projectID int64) context.Context {
	return context.WithValue(ctx, projectKey{}, projectID)
}

// ProjectFromContext returns the project_id installed by WithProject and a
// boolean indicating whether one was set.
func ProjectFromContext(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(projectKey{}).(int64)
	if !ok || v == 0 {
		return 0, false
	}
	return v, true
}

// Pool wraps a pgxpool with a tenant-aware transaction helper.
type Pool struct {
	pool             *pgxpool.Pool
	statementTimeout time.Duration
	readOnly         bool
}

// NewPool constructs a Pool from an existing pgxpool. The caller retains
// ownership of the pgxpool's lifecycle.
func NewPool(p *pgxpool.Pool) *Pool {
	return &Pool{pool: p}
}

// NewPoolWithTimeout is like NewPool but also installs a per-transaction
// statement timeout. Zero means "leave the server default."
func NewPoolWithTimeout(p *pgxpool.Pool, statementTimeout time.Duration) *Pool {
	return &Pool{pool: p, statementTimeout: statementTimeout}
}

// NewReadPoolWithTimeout is like NewPoolWithTimeout but opens read-only
// transactions in Q. Route only staleness-tolerant reads here; a write
// accidentally sent through it is rejected by Postgres rather than run.
func NewReadPoolWithTimeout(p *pgxpool.Pool, statementTimeout time.Duration) *Pool {
	return &Pool{pool: p, statementTimeout: statementTimeout, readOnly: true}
}

// Stat exposes the underlying pgxpool statistics for pool-health metrics.
func (p *Pool) Stat() *pgxpool.Stat {
	return p.pool.Stat()
}

// Q runs fn inside a transaction with `app.tenant_id` set to the tenant
// extracted from ctx. The transaction is committed if fn returns nil and
// rolled back otherwise. A deferred rollback guarded by `committed` runs on
// every exit path — including a commit error — so a partially failed
// commit cannot leak a dangling tx into the connection pool.
func (p *Pool) Q(ctx context.Context, fn func(pgx.Tx) error) error {
	tenantID, err := TenantFromContext(ctx)
	if err != nil {
		return err
	}

	txOpts := pgx.TxOptions{}
	if p.readOnly {
		txOpts.AccessMode = pgx.ReadOnly
	} else {
		release, err := takePlaces(ctx)
		if err != nil {
			return fmt.Errorf("wait for a place: %w", err)
		}
		defer release()
	}
	tx, err := p.pool.BeginTx(ctx, txOpts)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	// Both GUCs in one statement: set_config(..., true) is SET LOCAL, and one
	// round trip instead of two matters on the cross-region write path.
	setup := "SELECT set_config('app.tenant_id', $1, true)"
	args := []any{strconv.FormatInt(tenantID, 10)}
	if p.statementTimeout > 0 {
		setup = "SELECT set_config('app.tenant_id', $1, true), set_config('statement_timeout', $2, true)"
		args = append(args, strconv.FormatInt(p.statementTimeout.Milliseconds(), 10))
	}
	if _, err = tx.Exec(ctx, setup, args...); err != nil {
		return fmt.Errorf("set app.tenant_id: %w", err)
	}

	if !p.readOnly {
		if err = runTxCheck(ctx, tx); err != nil {
			return err
		}
	}
	if err = fn(tx); err != nil {
		return err
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	committed = true
	return nil
}

// ListenChannel acquires a dedicated connection, issues LISTEN <channel>,
// and dispatches each notification's payload to fn. Returns nil on
// ctx.Done() and a wrapped error on connection failure (the caller decides
// whether to reconnect — typically a background loop with backoff).
//
// The underlying connection is force-closed on return so pgxpool evicts
// it rather than returning a LISTEN-tainted conn to the shared pool. pgx
// does not auto-issue UNLISTEN on Release, and a later Q()/BootstrapQ()
// borrowing that conn would receive async NOTIFY frames mid-query.
func (p *Pool) ListenChannel(ctx context.Context, channel string, fn func(payload string)) error {
	return p.ListenChannelReady(ctx, channel, nil, fn)
}

// ListenChannelReady is ListenChannel with a callback after LISTEN succeeds.
// The callback can flush state accumulated while a reconnect was in progress.
// Idle connections are pinged periodically so a silently dropped connection
// triggers the caller's reconnect path instead of waiting forever.
func (p *Pool) ListenChannelReady(ctx context.Context, channel string, ready func(), fn func(payload string)) error {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("listen acquire: %w", err)
	}
	defer func() {
		// Force the pool to discard this conn rather than reuse it.
		_ = conn.Conn().Close(context.Background())
		conn.Release()
	}()

	// Postgres LISTEN does not accept parameterized identifiers; quote via
	// pgx.Identifier so a future dynamic channel name can't be injected.
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if ready != nil {
		ready()
	}
	return listenForNotifications(ctx, conn.Conn(), fn, listenWaitTimeout, listenPingTimeout)
}

const (
	listenWaitTimeout = 30 * time.Second
	listenPingTimeout = 5 * time.Second
)

type listenConnection interface {
	WaitForNotification(context.Context) (*pgconn.Notification, error)
	Ping(context.Context) error
}

func listenForNotifications(
	ctx context.Context,
	conn listenConnection,
	fn func(payload string),
	waitTimeout time.Duration,
	pingTimeout time.Duration,
) error {
	for {
		waitCtx, cancelWait := context.WithTimeout(ctx, waitTimeout)
		n, err := conn.WaitForNotification(waitCtx)
		cancelWait()
		if err == nil {
			fn(n.Payload)
			continue
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return nil
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("wait notification: %w", err)
		}

		pingCtx, cancelPing := context.WithTimeout(ctx, pingTimeout)
		err = conn.Ping(pingCtx)
		cancelPing()
		if err != nil {
			return fmt.Errorf("listen liveness: %w", err)
		}
	}
}

// Notify sends a NOTIFY on channel with payload on a pooled connection,
// outside any transaction. Use this for post-commit wakeups: issuing NOTIFY
// inside a writing transaction takes a cluster-global lock held through the
// commit's fsync, serializing those commits. Sending it afterwards on its own
// keeps that lock off the write path. Best-effort by design — callers that
// have a fallback poll can log and ignore the error.
func (p *Pool) Notify(ctx context.Context, channel, payload string) error {
	if _, err := p.pool.Exec(ctx, "SELECT pg_notify($1, $2)", channel, payload); err != nil {
		return fmt.Errorf("notify %s: %w", channel, err)
	}
	return nil
}

// BootstrapQ runs fn inside a transaction before a tenant context exists.
// Keep this for narrow bootstrap paths such as control panel tenant creation;
// tenant-scoped request handlers should use Q so RLS receives app.tenant_id.
func (p *Pool) BootstrapQ(ctx context.Context, fn func(pgx.Tx) error) error {
	release, err := takePlaces(ctx)
	if err != nil {
		return fmt.Errorf("wait for a place: %w", err)
	}
	defer release()
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	if err = runTxCheck(ctx, tx); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	committed = true
	return nil
}

// ServerSecret returns the server_secrets value stored under name, or nil when
// there is no such row.
func (p *Pool) ServerSecret(ctx context.Context, name string) ([]byte, error) {
	var value []byte
	err := p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		value, qerr = sqlcgen.New(tx).GetServerSecret(ctx, name)
		return qerr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load: %w", err)
	}
	return value, nil
}

// EnsureServerSecret stores fresh under name unless a row already exists, then
// returns the stored value. It reads back rather than trusting its own insert:
// a racing instance may have won the ON CONFLICT, and everyone must converge
// on the same value.
func (p *Pool) EnsureServerSecret(ctx context.Context, name string, fresh []byte) ([]byte, error) {
	if err := p.BootstrapQ(ctx, func(tx pgx.Tx) error {
		_, qerr := sqlcgen.New(tx).InsertServerSecret(ctx, sqlcgen.InsertServerSecretParams{
			Name:  name,
			Value: fresh,
		})
		return qerr
	}); err != nil {
		return nil, fmt.Errorf("persist: %w", err)
	}
	stored, err := p.ServerSecret(ctx, name)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, errors.New("missing after insert")
	}
	return stored, nil
}
