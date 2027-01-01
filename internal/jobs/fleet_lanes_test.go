package jobs

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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

// oneCall is a lane with one call that records its connection.
func oneCall(log *callLog, tenant, conn int64) lane {
	return lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
		return call(func(context.Context) error {
			log.add(conn)
			return nil
		})
	}}
}

// hanging is a lane whose calls wait for the end of their context.
func hanging(log *callLog, tenant, conn int64) lane {
	return lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
		for {
			if err := call(func(ctx context.Context) error {
				log.add(conn)
				<-ctx.Done()
				return ctx.Err()
			}); err != nil {
				return err
			}
		}
	}}
}

func TestRunLanes_should_end_a_hanging_call_at_the_call_timeout(t *testing.T) {
	log := newCallLog()
	begin := time.Now()

	err := runLanes(t.Context(), []lane{hanging(log, 1, 10)}, laneSettings{workers: 4, callTimeout: 50 * time.Millisecond}, nil)

	assert.Equal(t, []bool{true, true}, []bool{errors.Is(err, context.DeadlineExceeded), time.Since(begin) < time.Second})
}

func TestRunLanes_should_end_a_lane_after_its_first_failed_call(t *testing.T) {
	log := newCallLog()
	failing := lane{tenant: 1, conn: 10, run: func(call laneCall) error {
		for range 3 {
			if err := call(func(context.Context) error {
				log.add(10)
				return errors.New("cluster down")
			}); err != nil {
				return err
			}
		}
		return nil
	}}

	_ = runLanes(t.Context(), []lane{failing}, laneSettings{workers: 1}, nil)

	assert.Equal(t, []int64{10}, log.order())
}

// slowCall is a lane with one call of 100ms.
func slowCall(log *callLog, tenant, conn int64) lane {
	return lane{tenant: tenant, conn: conn, run: func(call laneCall) error {
		return call(func(context.Context) error {
			log.add(conn)
			time.Sleep(100 * time.Millisecond)
			return nil
		})
	}}
}

// Four hanging connections of one tenant hold at most half of the workers
// while another tenant has work that waits, so each lane of that tenant
// starts long before a hanging call ends.
func TestRunLanes_should_not_let_one_tenant_hold_every_worker(t *testing.T) {
	log := newCallLog()
	lanes := []lane{
		hanging(log, 1, 10), hanging(log, 1, 11), hanging(log, 1, 12), hanging(log, 1, 13),
		slowCall(log, 2, 20), slowCall(log, 2, 21), slowCall(log, 2, 22), slowCall(log, 2, 23),
	}

	_ = runLanes(t.Context(), lanes, laneSettings{workers: 4, callTimeout: 2 * time.Second}, nil)

	assert.Less(t, log.times[23], time.Second)
}

func TestRunLanes_should_take_the_tenants_in_turn(t *testing.T) {
	log := newCallLog()
	lanes := []lane{oneCall(log, 1, 10), oneCall(log, 1, 11), oneCall(log, 1, 12), oneCall(log, 2, 20)}

	_ = runLanes(t.Context(), lanes, laneSettings{workers: 1}, nil)

	assert.Equal(t, []int64{10, 20, 11, 12}, log.order())
}

func TestRunLanes_should_give_each_lane_its_share_of_the_calls(t *testing.T) {
	log := newCallLog()
	many := func(conn int64) lane {
		return lane{tenant: conn, conn: conn, run: func(call laneCall) error {
			for range 5 {
				if err := call(func(context.Context) error {
					log.add(conn)
					return nil
				}); err != nil {
					return err
				}
			}
			return nil
		}}
	}

	_ = runLanes(t.Context(), []lane{many(10), many(20)}, laneSettings{workers: 2, calls: 4}, nil)

	assert.Len(t, log.order(), 4)
}

func TestRunLanes_should_start_no_lane_after_the_part_ends(t *testing.T) {
	log := newCallLog()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_ = runLanes(ctx, []lane{hanging(log, 1, 10), oneCall(log, 2, 20)}, laneSettings{workers: 1, callTimeout: 5 * time.Second}, nil)

	assert.Equal(t, []int64{10}, log.order())
}

// A connection whose work failed in the last run gives its turn to the
// other connections of its tenant, and a tenant whose connections all failed
// gives its turn to the other tenants.
func TestRunLanes_should_put_a_connection_that_failed_last_after_the_others(t *testing.T) {
	turns := NewConnectionTurns()
	failing := lane{tenant: 1, conn: 10, run: func(call laneCall) error {
		return call(func(context.Context) error { return errors.New("cluster down") })
	}}
	_ = runLanes(t.Context(), []lane{failing}, laneSettings{workers: 1}, turns)
	log := newCallLog()

	_ = runLanes(t.Context(), []lane{oneCall(log, 1, 10), oneCall(log, 1, 11), oneCall(log, 2, 20)}, laneSettings{workers: 1}, turns)

	assert.Equal(t, []int64{11, 20, 10}, log.order())
}

func TestRunLanes_should_put_a_tenant_whose_connections_failed_after_the_others(t *testing.T) {
	turns := NewConnectionTurns()
	failing := lane{tenant: 1, conn: 10, run: func(call laneCall) error {
		return call(func(context.Context) error { return errors.New("cluster down") })
	}}
	_ = runLanes(t.Context(), []lane{failing}, laneSettings{workers: 1}, turns)
	log := newCallLog()

	_ = runLanes(t.Context(), []lane{oneCall(log, 1, 10), oneCall(log, 2, 20)}, laneSettings{workers: 1}, turns)

	assert.Equal(t, []int64{20, 10}, log.order())
}
