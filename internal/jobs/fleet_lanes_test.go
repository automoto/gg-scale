package jobs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// callLog records the order of the calls of a test.
type callLog struct {
	mu    sync.Mutex
	calls []int64
	times map[int64]time.Duration
	begin time.Time
}

func newCallLog() *callLog { return &callLog{times: map[int64]time.Duration{}, begin: time.Now()} }

func (c *callLog) add(conn int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, conn)
	if _, ok := c.times[conn]; !ok {
		c.times[conn] = time.Since(c.begin)
	}
}

func (c *callLog) order() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64(nil), c.calls...)
}

// oneCall is a lane with one plugin call that works and records its
// connection.
func oneCall(log *callLog, tenant, conn int64) lane {
	return lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
		return call(func(ctx context.Context) error {
			fleet.NotePluginCall(ctx)
			log.add(conn)
			return nil
		})
	}}
}

// hanging is a lane whose plugin calls wait for the end of their context.
func hanging(log *callLog, tenant, conn int64) lane {
	return lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
		for {
			if err := call(func(ctx context.Context) error {
				fleet.NotePluginCall(ctx)
				log.add(conn)
				<-ctx.Done()
				fleet.NotePluginFailure(ctx)
				return ctx.Err()
			}); err != nil {
				return err
			}
		}
	}}
}

// failing is a lane with one plugin call that fails.
func failing(tenant, conn int64) lane {
	return lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
		return call(func(ctx context.Context) error {
			fleet.NotePluginCall(ctx)
			fleet.NotePluginFailure(ctx)
			return fleet.ErrConnectionUnreachable
		})
	}}
}

// many is a lane of its own tenant that makes n plugin calls.
func many(log *callLog, conn int64, n int) lane {
	return lane{tenant: conn, conn: conn, run: func(call laneCall) error {
		for range n {
			if err := call(func(ctx context.Context) error {
				fleet.NotePluginCall(ctx)
				log.add(conn)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}}
}

// memTurns keeps turns as dbTurns does, in memory: an attempt time for each
// connection and a failure time for each part. Its clock only moves
// forward, so two writes never get the same time.
type memTurns struct {
	mu        sync.Mutex
	tick      time.Time
	attempted map[int64]time.Time
	failed    map[string]map[int64]time.Time
}

func newMemTurns() *memTurns {
	return &memTurns{tick: time.Unix(1000, 0), attempted: map[int64]time.Time{}, failed: map[string]map[int64]time.Time{}}
}

func (m *memTurns) now() time.Time {
	m.tick = m.tick.Add(time.Microsecond)
	return m.tick
}

func (m *memTurns) part(p string) turnBook { return memPart{m: m, part: p} }

// turnOf returns the turn that the next part reads for conn.
func (m *memTurns) turnOf(conn int64) turn {
	return m.part(partStop).turns(context.Background(), []lane{{conn: conn}})[conn]
}

type memPart struct {
	m    *memTurns
	part string
}

func (p memPart) turns(_ context.Context, lanes []lane) map[int64]turn {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	out := map[int64]turn{}
	for _, l := range lanes {
		var tn turn
		tn.attemptedAt = p.m.attempted[l.conn]
		for _, byConn := range p.m.failed {
			if at := byConn[l.conn]; at.After(tn.failedAt) {
				tn.failedAt = at
			}
		}
		out[l.conn] = tn
	}
	return out
}

func (p memPart) attempted(_ context.Context, l lane) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	p.m.attempted[l.conn] = p.m.now()
}

func (p memPart) finished(_ context.Context, l lane, failed bool) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if p.m.failed[p.part] == nil {
		p.m.failed[p.part] = map[int64]time.Time{}
	}
	if failed {
		p.m.failed[p.part][l.conn] = p.m.now()
		return
	}
	delete(p.m.failed[p.part], l.conn)
}

func TestRunLanes_should_end_a_hanging_call_at_the_row_call_timeouts(t *testing.T) {
	log := newCallLog()
	begin := time.Now()

	err := runLanes(t.Context(), []lane{hanging(log, 1, 10)}, laneSettings{workers: 4, callTimeout: 50 * time.Millisecond, calls: 100}, noTurns{})

	took := time.Since(begin)
	assert.Equal(t, []bool{true, true, true}, []bool{errors.Is(err, context.DeadlineExceeded), took >= rowPluginCalls*50*time.Millisecond, took < time.Second}, took)
}

// One call of a lane (the work on one row: the state, the stop by the
// reference and the stop by the label) gets three call timeouts; the Manager
// gives each plugin call in it one (fleet.WithJobCall).
func TestRunLanes_should_give_each_call_of_a_lane_three_call_timeouts(t *testing.T) {
	var limit time.Duration
	l := lane{tenant: 1, conn: 10, run: func(call laneCall) error {
		return call(func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			limit = time.Until(deadline)
			return nil
		})
	}}

	_ = runLanes(t.Context(), []lane{l}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, noTurns{})

	assert.InDelta(t, float64(3*time.Second), float64(limit), float64(100*time.Millisecond))
}

func TestRunLanes_should_end_a_lane_after_its_first_failed_call(t *testing.T) {
	log := newCallLog()
	l := lane{tenant: 1, conn: 10, run: func(call laneCall) error {
		for range 3 {
			if err := call(func(ctx context.Context) error {
				fleet.NotePluginCall(ctx)
				fleet.NotePluginFailure(ctx)
				log.add(10)
				return fleet.ErrConnectionUnreachable
			}); err != nil {
				return err
			}
		}
		return nil
	}}

	_ = runLanes(t.Context(), []lane{l}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, noTurns{})

	assert.Equal(t, []int64{10}, log.order())
}

// peak records the largest number of calls of one tenant at the same time.
type peak struct {
	now, max atomic.Int32
}

func (p *peak) lane(tenant, conn int64, hold time.Duration) lane {
	return lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
		return call(func(ctx context.Context) error {
			n := p.now.Add(1)
			defer p.now.Add(-1)
			for {
				m := p.max.Load()
				if n <= m || p.max.CompareAndSwap(m, n) {
					break
				}
			}
			select {
			case <-time.After(hold):
			case <-ctx.Done():
			}
			return nil
		})
	}}
}

// While another tenant has lanes that wait, one tenant runs at most half of
// the workers (tenantWorkerDivisor): four of eight.
func TestRunLanes_should_give_one_tenant_at_most_half_of_the_workers(t *testing.T) {
	var p peak
	var lanes []lane
	for i := range int64(6) {
		lanes = append(lanes, p.lane(1, 10+i, 300*time.Millisecond))
	}
	// Tenant 2 has lanes that wait for the whole 300ms.
	other := &peak{}
	for i := range int64(20) {
		lanes = append(lanes, other.lane(2, 100+i, 100*time.Millisecond))
	}

	_ = runLanes(t.Context(), lanes, laneSettings{workers: 8, callTimeout: time.Second, calls: 100}, noTurns{})

	assert.Equal(t, int32(4), p.max.Load())
}

func TestRunLanes_should_take_the_tenants_in_turn(t *testing.T) {
	log := newCallLog()
	lanes := []lane{oneCall(log, 1, 10), oneCall(log, 1, 11), oneCall(log, 1, 12), oneCall(log, 2, 20)}

	_ = runLanes(t.Context(), lanes, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, noTurns{})

	assert.Equal(t, []int64{10, 20, 11, 12}, log.order())
}

func TestRunLanes_should_give_each_lane_its_share_of_the_calls(t *testing.T) {
	log := newCallLog()

	_ = runLanes(t.Context(), []lane{many(log, 10, 5), many(log, 20, 5)}, laneSettings{workers: 2, callTimeout: time.Second, calls: 4}, noTurns{})

	assert.Equal(t, []int{2, 2}, []int{count(log.order(), 10), count(log.order(), 20)})
}

// A lane gets at least two calls (the list of the servers and the work on
// one row), also when the calls of the part divided by the workers is one.
func TestRunLanes_should_give_each_lane_at_least_two_calls(t *testing.T) {
	log := newCallLog()

	_ = runLanes(t.Context(), []lane{many(log, 10, 5), many(log, 20, 5)}, laneSettings{workers: 2, callTimeout: time.Second, calls: 3}, noTurns{})

	assert.Len(t, log.order(), 3)
}

func count(calls []int64, conn int64) int {
	n := 0
	for _, c := range calls {
		if c == conn {
			n++
		}
	}
	return n
}

// calls is the largest number of calls of all lanes of the part
// (FLEET_CONNECTION_STOPS_PER_RUN): ten lanes of two workers make four
// calls in all, not four for each pair of lanes.
func TestRunLanes_should_make_at_most_calls_in_all_lanes(t *testing.T) {
	log := newCallLog()
	var lanes []lane
	for conn := int64(1); conn <= 10; conn++ {
		lanes = append(lanes, many(log, conn, 5))
	}

	_ = runLanes(t.Context(), lanes, laneSettings{workers: 2, callTimeout: time.Second, calls: 4}, noTurns{})

	assert.Len(t, log.order(), 4)
}

func TestRunLanes_should_start_no_lane_after_the_part_ends(t *testing.T) {
	log := newCallLog()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_ = runLanes(ctx, []lane{hanging(log, 1, 10), oneCall(log, 2, 20)}, laneSettings{workers: 1, callTimeout: 5 * time.Second, calls: 100}, noTurns{})

	assert.Equal(t, []int64{10}, log.order())
}

// A connection whose work failed gives its turn to the other connections of
// its tenant, and the tenant takes the turn of its best connection.
func TestRunLanes_should_put_a_connection_that_failed_after_the_others(t *testing.T) {
	turns := newMemTurns()
	_ = runLanes(t.Context(), []lane{failing(1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))
	log := newCallLog()

	_ = runLanes(t.Context(), []lane{oneCall(log, 1, 10), oneCall(log, 1, 11), oneCall(log, 2, 20)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))

	assert.Equal(t, []int64{11, 20, 10}, log.order())
}

func TestRunLanes_should_put_a_tenant_whose_connections_failed_after_the_others(t *testing.T) {
	turns := newMemTurns()
	_ = runLanes(t.Context(), []lane{failing(1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))
	log := newCallLog()

	_ = runLanes(t.Context(), []lane{oneCall(log, 1, 10), oneCall(log, 2, 20)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))

	assert.Equal(t, []int64{20, 10}, log.order())
}

// With no failure, the connection tried least recently (or never) comes
// first, so the connections that one run did not reach come first in the
// next.
func TestRunLanes_should_put_a_connection_never_tried_first(t *testing.T) {
	turns := newMemTurns()
	_ = runLanes(t.Context(), []lane{oneCall(newCallLog(), 1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))
	log := newCallLog()

	_ = runLanes(t.Context(), []lane{oneCall(log, 1, 10), oneCall(log, 2, 20)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))

	assert.Equal(t, []int64{20, 10}, log.order())
}

// A call of the same part that works ends the failure at once.
func TestRunLanes_should_clear_the_failure_of_a_part_after_a_call_that_works(t *testing.T) {
	turns := newMemTurns()
	_ = runLanes(t.Context(), []lane{failing(1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))

	_ = runLanes(t.Context(), []lane{oneCall(newCallLog(), 1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))

	assert.True(t, turns.turnOf(10).failedAt.IsZero())
}

// One part does not clear the failure of another: a failed stop stays after
// a probe of the same connection that works.
func TestRunLanes_should_keep_a_failed_stop_after_a_probe_of_the_same_connection(t *testing.T) {
	turns := newMemTurns()
	_ = runLanes(t.Context(), []lane{failing(1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))

	_ = runLanes(t.Context(), []lane{oneCall(newCallLog(), 1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partProbe))

	assert.False(t, turns.turnOf(10).failedAt.IsZero())
}

// A call that made no plugin call (a row with nothing to stop, a refusal of
// this host, a busy connection) records the attempt but no result.
func TestRunLanes_should_record_no_result_for_a_lane_that_reached_no_plugin(t *testing.T) {
	turns := newMemTurns()
	_ = runLanes(t.Context(), []lane{failing(1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))
	idle := lane{tenant: 1, conn: 10, run: func(call laneCall) error {
		return call(func(context.Context) error { return fleet.ErrConnectionBusy })
	}}

	_ = runLanes(t.Context(), []lane{idle}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partStop))

	assert.False(t, turns.turnOf(10).failedAt.IsZero())
}

// A probe whose lookup of the stored address failed made no plugin call,
// but its failure goes in the order of its part.
func TestRunLanes_should_record_a_failed_lookup_with_no_plugin_call(t *testing.T) {
	turns := newMemTurns()

	_ = runLanes(t.Context(), []lane{lookupFailure(1, 10, fleet.ErrConnectionUnreachable)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partProbe))

	assert.False(t, turns.turnOf(10).failedAt.IsZero())
}

// lookupFailure is a probe lane whose lookup of the stored address fails
// with err.
func lookupFailure(tenant, conn int64, err error) lane {
	return lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
		return call(func(ctx context.Context) error {
			fleet.NoteLookupFailure(ctx)
			return err
		})
	}}
}

// A probe that works after a failed lookup clears the failure of the probe
// part, so the connection comes forward again.
func TestRunLanes_should_clear_a_failed_lookup_after_a_probe_that_works(t *testing.T) {
	turns := newMemTurns()
	_ = runLanes(t.Context(), []lane{lookupFailure(1, 10, fleet.ErrConnectionUnreachable)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partProbe))

	_ = runLanes(t.Context(), []lane{oneCall(newCallLog(), 1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partProbe))

	assert.True(t, turns.turnOf(10).failedAt.IsZero())
}

// A failed lookup puts the connection after one of another tenant that did
// not fail.
func TestRunLanes_should_order_a_failed_lookup_after_a_connection_that_did_not_fail(t *testing.T) {
	turns := newMemTurns()
	_ = runLanes(t.Context(), []lane{lookupFailure(1, 10, fleet.ErrConnectionTimeout), oneCall(newCallLog(), 2, 20)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, turns.part(partProbe))

	tenants, _ := orderLanes([]lane{{tenant: 1, conn: 10}, {tenant: 2, conn: 20}}, turns.part(partProbe).turns(t.Context(), []lane{{conn: 10}, {conn: 20}}))

	assert.Equal(t, []int64{2, 1}, tenants)
}

// A failed lookup is no failed plugin call: a stop that ran under the same
// context is no failed stop.
func TestNoteLookupFailure_should_not_make_a_failed_plugin_call(t *testing.T) {
	ctx, started := fleet.WithJobCall(t.Context(), time.Second)

	fleet.NoteLookupFailure(ctx)

	assert.Equal(t, []bool{false, false}, []bool{started(), fleet.JobPluginCallFailed(ctx)})
}

// A lane that got no call (the calls of the part were made) keeps its
// place: no attempt is recorded.
func TestRunLanes_should_record_no_attempt_for_a_lane_with_no_call(t *testing.T) {
	turns := newMemTurns()

	_ = runLanes(t.Context(), []lane{oneCall(newCallLog(), 1, 10), oneCall(newCallLog(), 2, 20)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 1}, turns.part(partStop))

	assert.Equal(t, []bool{false, true}, []bool{turns.turnOf(10).attemptedAt.IsZero(), turns.turnOf(20).attemptedAt.IsZero()})
}

// The end of the part cuts a hanging call: its failure is recorded.
func TestRunLanes_should_record_a_hanging_connection_cut_by_the_part_end(t *testing.T) {
	turns := newMemTurns()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	_ = runLanes(ctx, []lane{hanging(newCallLog(), 1, 10)}, laneSettings{workers: 1, callTimeout: 100 * time.Millisecond, calls: 100}, turns.part(partStop))

	assert.False(t, turns.turnOf(10).failedAt.IsZero())
}

// hangersAhead is n tenants with one hanging connection each, ahead of
// healthy tenant 1000 with connection 1000.
func hangersAhead(log *callLog, n int64) []lane {
	var lanes []lane
	for tenant := int64(1); tenant <= n; tenant++ {
		lanes = append(lanes, hanging(log, tenant, tenant*10))
	}
	return append(lanes, oneCall(log, 1000, 1000))
}

// servedRun runs parts with the same turns until the healthy tenant is
// served, and returns the number of the run (0: not in five runs).
func servedRun(t *testing.T, hangers int64, s laneSettings, part time.Duration) int {
	t.Helper()
	turns := newMemTurns()
	for run := 1; run <= 5; run++ {
		log := newCallLog()
		ctx, cancel := context.WithTimeout(t.Context(), part)
		_ = runLanes(ctx, hangersAhead(log, hangers), s, turns.part(partStop))
		cancel()
		if slices.Contains(log.order(), 1000) {
			return run
		}
	}
	return 0
}

// The bound of .env.example: with C workers, a healthy tenant behind H
// hanging connections of other tenants with no recorded failure is served
// in run ceil((H + 1) / C). With the default ratio (eight workers, a call
// timeout of half the part) that is the next run up to 15 hanging
// connections.
func TestRunLanes_should_serve_a_healthy_tenant_at_the_latest_in_run_ceil_h_plus_one_over_c_at_the_default_ratio(t *testing.T) {
	s := laneSettings{workers: 8, callTimeout: 100 * time.Millisecond, calls: 100}
	tests := []struct {
		hangers int64
		run     int
	}{{8, 2}, {15, 2}, {16, 3}}
	for _, tt := range tests {
		t.Run(time.Duration(tt.hangers).String(), func(t *testing.T) {
			assert.Equal(t, tt.run, servedRun(t, tt.hangers, s, 200*time.Millisecond))
		})
	}
}

// The same at the largest call timeout (one third of the budget, so equal
// to the part): a hanging call holds its worker to the end of the part.
func TestRunLanes_should_serve_a_healthy_tenant_at_the_latest_in_run_ceil_h_plus_one_over_c_at_the_largest_call_timeout(t *testing.T) {
	s := laneSettings{workers: 8, callTimeout: 200 * time.Millisecond, calls: 100}
	tests := []struct {
		hangers int64
		run     int
	}{{8, 2}, {15, 2}, {16, 3}}
	for _, tt := range tests {
		t.Run(time.Duration(tt.hangers).String(), func(t *testing.T) {
			assert.Equal(t, tt.run, servedRun(t, tt.hangers, s, 200*time.Millisecond))
		})
	}
}

// Each part gets one third of the budget, and a part that runs past its end
// takes the time from the next part only.
func TestPartEnds_should_give_each_part_one_third_of_the_budget(t *testing.T) {
	start := time.Unix(1000, 0)

	ends := partEnds(start, 30*time.Second)

	assert.Equal(t, [budgetParts]time.Time{start.Add(10 * time.Second), start.Add(20 * time.Second), start.Add(30 * time.Second)}, ends)
}
