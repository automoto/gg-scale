package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
)

// lane is the work of one connection in one part of a run of the fleet
// cleanup job. Its calls run one after another, so one connection never holds
// more than one worker.
type lane struct {
	tenant int64
	conn   int64
	// run makes the calls of the lane with call, and returns at the first
	// error that ends the work of the connection for this run. It never
	// returns errLaneFull or errPartEnded joined with another error.
	run func(call laneCall) error
}

// laneCall runs one call of a lane: the work on one row, or one list of the
// servers of the connection. It returns errPartEnded when the part has ended
// and errLaneFull when the lane or the part has made its calls, with no call.
type laneCall func(fn func(ctx context.Context) error) error

var (
	// errLaneFull ends a lane that has made its share of the calls, or whose
	// part has made all of its calls; the rest waits for the next run.
	errLaneFull = errors.New("fleet connections: the calls of this connection for this run are made")
	// errPartEnded ends a lane whose part ended before its next call.
	errPartEnded = errors.New("fleet connections: the part of the run has ended")
)

// rowPluginCalls is the largest number of plugin calls of one call of a
// lane: the state of the server, a stop by the saved reference and a stop by
// the label. The call gets this many call timeouts, the wait for a call slot
// included.
const rowPluginCalls = 3

// minLaneShare is the smallest share of the calls of a part that a lane
// gets: the list of the servers of a connection and the work on one row. With
// less, the reconcile of a connection could list its servers in each run and
// never end a row.
const minLaneShare = 2

// tenantWorkerDivisor divides the workers: while another tenant has lanes
// that wait, one tenant runs at most workers/tenantWorkerDivisor of them.
const tenantWorkerDivisor = 2

type laneSettings struct {
	// workers is the number of lanes that run at the same time.
	workers int
	// callTimeout limits each plugin call. One call of a lane gets
	// rowPluginCalls of it. Zero means no limit.
	callTimeout time.Duration
	// calls is the largest number of calls of all lanes of the part
	// together; each lane also gets at most an equal share of it. Zero means
	// no limit.
	calls int
}

// turn is the place of a connection in the order of a part: when a job
// call on it last failed (in the failure memory; zero for none) and when the
// job last tried it (zero for never).
type turn struct {
	failedAt    time.Time
	attemptedAt time.Time
}

// turnBook keeps the turns of the connections across runs and hosts.
type turnBook interface {
	// turns returns the turn of each connection of lanes that has one.
	turns(ctx context.Context, lanes []lane) map[int64]turn
	// attempted records that the first call of l starts.
	attempted(ctx context.Context, l lane)
	// finished records the end of a lane that reached the plugin, or whose
	// probe lookup failed: failed sets the failure of the part, otherwise it
	// clears it.
	finished(ctx context.Context, l lane, failed bool)
}

// runLanes runs the lanes of one part with s.workers at the same time, until
// all have ended or ctx ends; after ctx ends no lane starts, and the lanes
// that run end with their calls. It is fair across tenants and connections:
//   - the connections that did not fail in the failure memory come first,
//     the least recently tried first; the failed ones follow, the oldest
//     failure first; the tenants take turns in the order of their first lane;
//   - while another tenant has lanes that wait, one tenant runs at most
//     workers/tenantWorkerDivisor of the workers;
//   - all lanes together make at most s.calls calls, and each lane at most
//     its share.
func runLanes(ctx context.Context, lanes []lane, s laneSettings, book turnBook) error {
	if len(lanes) == 0 {
		return nil
	}
	if book == nil {
		book = noTurns{}
	}
	workers := max(s.workers, 1)
	perTenant := max(1, workers/tenantWorkerDivisor)
	share := 0
	if s.calls > 0 {
		share = max(minLaneShare, s.calls/min(workers, len(lanes)))
	}
	total := newCallBudget(s.calls)
	tenants, queues := orderLanes(lanes, book.turns(ctx, lanes))
	var (
		mu   sync.Mutex
		errs []error
	)
	done := make(chan int64)
	inFlight := map[int64]int{}
	running, next := 0, 0
	for {
		for ctx.Err() == nil && running < workers {
			t, ok := pickTenant(tenants, queues, inFlight, perTenant, &next)
			if !ok {
				break
			}
			l := queues[t][0]
			queues[t] = queues[t][1:]
			inFlight[t]++
			running++
			go func() {
				if err := runLane(ctx, l, s.callTimeout, share, total, book); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
				done <- l.tenant
			}()
		}
		if running == 0 {
			break
		}
		t := <-done
		inFlight[t]--
		running--
	}
	return errors.Join(errs...)
}

// callBudget counts the calls of all lanes of a part.
type callBudget struct {
	max  int64
	used atomic.Int64
}

func newCallBudget(calls int) *callBudget { return &callBudget{max: int64(calls)} }

// take reports whether one more call may run, and counts it.
func (b *callBudget) take() bool {
	if b.max <= 0 {
		return true
	}
	if b.used.Add(1) <= b.max {
		return true
	}
	b.used.Add(-1)
	return false
}

// pickTenant returns the next tenant in turn with a lane that may start.
func pickTenant(tenants []int64, queues map[int64][]lane, inFlight map[int64]int, perTenant int, next *int) (int64, bool) {
	for i := range tenants {
		idx := (*next + i) % len(tenants)
		t := tenants[idx]
		if len(queues[t]) == 0 {
			continue
		}
		if inFlight[t] >= perTenant && othersWait(tenants, queues, t) {
			continue
		}
		*next = idx + 1
		return t, true
	}
	return 0, false
}

func othersWait(tenants []int64, queues map[int64][]lane, tenant int64) bool {
	for _, t := range tenants {
		if t != tenant && len(queues[t]) > 0 {
			return true
		}
	}
	return false
}

// runLane runs one lane. Each call gets rowPluginCalls call timeouts, and
// each plugin call in it one call timeout (fleet.WithJobCall). The first
// call records the attempt. When the lane reached the plugin, its end
// records whether a plugin call failed (fleet.JobPluginCallFailed): a
// failure also when the end of the part cut a call, because the write has
// its own short time. A database step after a plugin call that worked is no
// failure. A probe whose lookup of the stored address failed or was cut
// (fleet.JobLookupFailed) made no plugin call, and is a failure too.
func runLane(ctx context.Context, l lane, callTimeout time.Duration, share int, total *callBudget, book turnBook) error {
	calls := 0
	var failed, worked bool
	err := l.run(func(fn func(ctx context.Context) error) error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", errPartEnded, err)
		}
		if share > 0 && calls >= share {
			return errLaneFull
		}
		if !total.take() {
			return errLaneFull
		}
		if calls == 0 {
			book.attempted(ctx, l)
		}
		calls++
		cctx, cancel := ctx, context.CancelFunc(func() {})
		if callTimeout > 0 {
			cctx, cancel = context.WithTimeout(ctx, rowPluginCalls*callTimeout)
		}
		defer cancel()
		cctx, started := fleet.WithJobCall(cctx, callTimeout)
		err := fn(cctx)
		switch {
		case fleet.JobLookupFailed(cctx):
			failed = true // only a probe looks up a stored address
		case !started():
		case fleet.JobPluginCallFailed(cctx):
			failed = true
		default:
			worked = true
		}
		return err
	})
	if failed || worked {
		book.finished(ctx, l, failed)
	}
	if errors.Is(err, errLaneFull) || errors.Is(err, errPartEnded) {
		err = nil
	}
	return err
}

// orderLanes returns the tenants in their turn order and the lanes of each
// tenant in order: the connections that did not fail first, the least
// recently tried first, then the failed ones, the oldest failure first. A
// tenant takes the place of its first lane; ties keep the order of lanes.
func orderLanes(lanes []lane, turns map[int64]turn) ([]int64, map[int64][]lane) {
	pos := map[int64]int{}
	for i, l := range lanes {
		if _, ok := pos[l.tenant]; !ok {
			pos[l.tenant] = i
		}
	}
	ordered := slices.Clone(lanes)
	slices.SortStableFunc(ordered, func(a, b lane) int { return compareTurns(turns[a.conn], turns[b.conn]) })
	var tenants []int64
	first := map[int64]turn{}
	queues := map[int64][]lane{}
	for _, l := range ordered {
		if _, seen := queues[l.tenant]; !seen {
			tenants = append(tenants, l.tenant)
			first[l.tenant] = turns[l.conn]
		}
		queues[l.tenant] = append(queues[l.tenant], l)
	}
	slices.SortStableFunc(tenants, func(a, b int64) int {
		if c := compareTurns(first[a], first[b]); c != 0 {
			return c
		}
		return pos[a] - pos[b]
	})
	return tenants, queues
}

// compareTurns orders a connection with no recent failure before one with
// a failure; with no failure, the one tried less recently (or never) first;
// with failures, the older failure first.
func compareTurns(a, b turn) int {
	aFailed, bFailed := !a.failedAt.IsZero(), !b.failedAt.IsZero()
	switch {
	case aFailed != bFailed && !aFailed:
		return -1
	case aFailed != bFailed:
		return 1
	case aFailed:
		return a.failedAt.Compare(b.failedAt)
	}
	return a.attemptedAt.Compare(b.attemptedAt)
}

// noTurns keeps the order of the lanes and records nothing.
type noTurns struct{}

func (noTurns) turns(context.Context, []lane) map[int64]turn { return nil }
func (noTurns) attempted(context.Context, lane)              {}
func (noTurns) finished(context.Context, lane, bool)         {}

// The parts of the connection work, as RecordConnectionJobResult names them.
const (
	partStop      = "stop"
	partReconcile = "reconcile"
	partProbe     = "probe"
)

// dbTurns keeps the turns in fleet_connections, so every host of every
// region takes the same order. Each part has its own failure column: a call
// of one part that works clears only the failure of that part.
type dbTurns struct {
	pool *db.Pool
	part string
	// memory is how long a failure keeps its connection after the others
	// (FLEET_CONNECTION_FAILURE_MEMORY).
	memory time.Duration
	// write limits each write (FLEET_CONNECTION_RESULT_WRITE_TIMEOUT); it
	// runs also after the part has ended.
	write time.Duration
}

func (d dbTurns) turns(ctx context.Context, lanes []lane) map[int64]turn {
	out := map[int64]turn{}
	seen := map[int64]bool{}
	for _, l := range lanes {
		if seen[l.tenant] {
			continue
		}
		seen[l.tenant] = true
		tctx := db.WithTenant(ctx, l.tenant)
		err := d.pool.Q(tctx, func(tx pgx.Tx) error {
			rows, err := sqlcgen.New(tx).ListConnectionTurns(tctx, sqlcgen.ListConnectionTurnsParams{FailureMemory: interval(d.memory), Part: d.part})
			for _, r := range rows {
				out[r.ID] = turn{failedAt: r.FailedAt.Time, attemptedAt: r.AttemptedAt.Time}
			}
			return err
		})
		if err != nil {
			slog.WarnContext(ctx, "fleet connections: the turns of a tenant cannot be read; its connections keep the order of the rows", "tenant_id", l.tenant, "error", err)
		}
	}
	return out
}

func (d dbTurns) attempted(ctx context.Context, l lane) {
	d.store(ctx, l, func(ctx context.Context, q *sqlcgen.Queries) error {
		return q.MarkConnectionJobAttempt(ctx, l.conn)
	})
}

func (d dbTurns) finished(ctx context.Context, l lane, failed bool) {
	d.store(ctx, l, func(ctx context.Context, q *sqlcgen.Queries) error {
		return q.RecordConnectionJobResult(ctx, sqlcgen.RecordConnectionJobResultParams{ID: l.conn, Part: d.part, Failed: failed})
	})
}

// store runs one write with its own short time, also after ctx has ended.
func (d dbTurns) store(ctx context.Context, l lane, fn func(context.Context, *sqlcgen.Queries) error) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.write)
	defer cancel()
	wctx = db.WithTenant(wctx, l.tenant)
	if err := d.pool.Q(wctx, func(tx pgx.Tx) error { return fn(wctx, sqlcgen.New(tx)) }); err != nil {
		slog.WarnContext(ctx, "fleet connections: the turn of a connection cannot be stored", "connection_id", l.conn, "part", d.part, "error", err)
	}
}
