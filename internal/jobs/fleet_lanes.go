package jobs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// lane is the work of one connection in one part of a run of the fleet
// cleanup job. Its calls run one after another, so one connection never holds
// more than one worker.
type lane struct {
	tenant int64
	conn   int64
	// run makes the plugin calls of the lane with call, and returns at the
	// first error that ends the work of the connection for this run.
	run func(call laneCall) error
}

// laneCall runs one plugin call with the call timeout. It returns the error
// of the context of the part when the part has ended, and errLaneFull when
// the lane has made its share of the calls of the part.
type laneCall func(fn func(ctx context.Context) error) error

// errLaneFull ends a lane that has made its share of the calls; the rest of
// its work waits for the next run.
var errLaneFull = errors.New("fleet connections: the calls of this connection for this run are made")

type laneSettings struct {
	// workers is the number of lanes that run at the same time.
	workers int
	// callTimeout limits each call. Zero means no limit.
	callTimeout time.Duration
	// calls is the largest number of calls of all lanes of the part; each
	// lane gets an equal share. Zero means no limit.
	calls int
}

// runLanes runs the lanes of one part with s.workers at the same time, until
// all have ended or ctx ends; after ctx ends no lane starts, and the lanes
// that run end with their calls. It is fair across tenants and connections:
//   - the tenants take turns in the order of lanes, a tenant whose every
//     connection failed in the last run after the others;
//   - while another tenant has lanes that wait, one tenant runs at most half
//     of the workers;
//   - in a tenant, a connection that failed in the last run comes after the
//     others, and one that failed earlier before one that failed later;
//   - each lane makes at most its share of s.calls.
func runLanes(ctx context.Context, lanes []lane, s laneSettings, turns *ConnectionTurns) error {
	if len(lanes) == 0 {
		return nil
	}
	workers := max(s.workers, 1)
	perTenant := max(1, workers/2)
	share := 0
	if s.calls > 0 {
		share = max(1, s.calls/min(workers, len(lanes)))
	}
	tenants, queues := turns.queues(lanes)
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
				if err := runLane(ctx, l, s.callTimeout, share, turns); err != nil {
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

// runLane runs one lane. A call gets callTimeout, and the lane ends at its
// share of calls. The turn of the connection records whether the lane
// failed; a lane that the end of the part cut off did not fail.
func runLane(ctx context.Context, l lane, callTimeout time.Duration, share int, turns *ConnectionTurns) error {
	calls := 0
	err := l.run(func(fn func(ctx context.Context) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if share > 0 && calls >= share {
			return errLaneFull
		}
		calls++
		cctx, cancel := ctx, context.CancelFunc(func() {})
		if callTimeout > 0 {
			cctx, cancel = context.WithTimeout(ctx, callTimeout)
		}
		defer cancel()
		return fn(cctx)
	})
	if errors.Is(err, errLaneFull) {
		err = nil
	}
	if ctx.Err() == nil {
		turns.record(l.conn, err != nil)
	}
	return err
}

// turnMemory is how long a failed connection keeps its place after the
// others.
const turnMemory = time.Hour

// ConnectionTurns keeps, across the runs of the fleet cleanup job on this
// host, when the work on each connection last failed: a connection that
// failed gives its turn to the others in the next run. A nil ConnectionTurns
// keeps the order of the lanes.
type ConnectionTurns struct {
	mu     sync.Mutex
	failed map[int64]time.Time
}

// NewConnectionTurns returns turns with no failure.
func NewConnectionTurns() *ConnectionTurns {
	return &ConnectionTurns{failed: map[int64]time.Time{}}
}

func (t *ConnectionTurns) record(conn int64, failed bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if failed {
		t.failed[conn] = time.Now()
		return
	}
	delete(t.failed, conn)
}

// queues returns the tenants in their turn order and the lanes of each
// tenant in order.
func (t *ConnectionTurns) queues(lanes []lane) ([]int64, map[int64][]lane) {
	failedAt := t.snapshot()
	ordered := slices.Clone(lanes)
	slices.SortStableFunc(ordered, func(a, b lane) int {
		fa, aFailed := failedAt[a.conn]
		fb, bFailed := failedAt[b.conn]
		switch {
		case !aFailed && !bFailed:
			return 0
		case !aFailed:
			return -1
		case !bFailed:
			return 1
		}
		return fa.Compare(fb)
	})
	var healthy, failing []int64
	queues := map[int64][]lane{}
	for _, l := range ordered {
		if _, seen := queues[l.tenant]; !seen {
			// The first lane of a tenant is its best: it failed only if all did.
			if _, failed := failedAt[l.conn]; failed {
				failing = append(failing, l.tenant)
			} else {
				healthy = append(healthy, l.tenant)
			}
		}
		queues[l.tenant] = append(queues[l.tenant], l)
	}
	return keepInputOrder(lanes, healthy, failing), queues
}

// keepInputOrder returns the healthy tenants, then the failing ones, each in
// the order of their first lane in lanes.
func keepInputOrder(lanes []lane, healthy, failing []int64) []int64 {
	pos := map[int64]int{}
	for i, l := range lanes {
		if _, ok := pos[l.tenant]; !ok {
			pos[l.tenant] = i
		}
	}
	byPos := func(a, b int64) int { return pos[a] - pos[b] }
	slices.SortFunc(healthy, byPos)
	slices.SortFunc(failing, byPos)
	return append(healthy, failing...)
}

// snapshot returns the recent failures, and forgets the old ones.
func (t *ConnectionTurns) snapshot() map[int64]time.Time {
	out := map[int64]time.Time{}
	if t == nil {
		return out
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for conn, at := range t.failed {
		if time.Since(at) > turnMemory {
			delete(t.failed, conn)
			continue
		}
		out[conn] = at
	}
	return out
}
