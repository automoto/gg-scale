package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// lossyTurns is memTurns whose result writes (and, with noAttempt, attempt
// writes too) are lost, as when each write times out.
type lossyTurns struct {
	memPart
	noAttempt bool
}

func (l lossyTurns) attempted(ctx context.Context, ln lane) {
	if !l.noAttempt {
		l.memPart.attempted(ctx, ln)
	}
}

func (lossyTurns) finished(context.Context, lane, bool) {}

// servedRunWith is servedRun with a given book.
func servedRunWith(t *testing.T, hangers int64, s laneSettings, part time.Duration, book turnBook) int {
	t.Helper()
	for run := 1; run <= 5; run++ {
		log := newCallLog()
		ctx, cancel := context.WithTimeout(t.Context(), part)
		_ = runLanes(ctx, hangersAhead(log, hangers), s, book)
		cancel()
		for _, c := range log.order() {
			if c == 1000 {
				return run
			}
		}
	}
	return 0
}

// With the result writes lost, the attempt time alone still moves the
// hanging connections back, so the healthy tenant is served in the next run.
func TestRunLanes_should_serve_the_healthy_tenant_when_the_result_writes_are_lost(t *testing.T) {
	book := lossyTurns{memPart: memPart{m: newMemTurns(), part: partStop}}

	run := servedRunWith(t, 8, laneSettings{workers: 8, callTimeout: 100 * time.Millisecond, calls: 100}, 200*time.Millisecond, book)

	assert.Equal(t, 2, run)
}

// With all writes lost the order never changes: the bound depends on the
// writes.
func TestRunLanes_should_keep_the_order_when_all_writes_are_lost(t *testing.T) {
	book := lossyTurns{memPart: memPart{m: newMemTurns(), part: partStop}, noAttempt: true}

	run := servedRunWith(t, 8, laneSettings{workers: 8, callTimeout: 100 * time.Millisecond, calls: 100}, 200*time.Millisecond, book)

	assert.Equal(t, 0, run)
}
