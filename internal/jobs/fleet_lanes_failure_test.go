package jobs

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// noTurns keeps the order of the lanes and records nothing.
type noTurns struct{}

func (noTurns) turns(context.Context, []lane) map[int64]turn { return nil }
func (noTurns) attempted(context.Context, lane)              {}
func (noTurns) finished(context.Context, lane, bool)         {}

// resultBook records the result of each lane end.
type resultBook struct {
	noTurns
	mu      sync.Mutex
	results []bool
}

func (b *resultBook) finished(_ context.Context, _ lane, failed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.results = append(b.results, failed)
}

// A plugin call that worked, followed by a database step that timed out
// (as a probe whose health write timed out), is no failure of the part.
func TestRunLanes_should_not_count_a_database_timeout_after_a_plugin_call_that_worked(t *testing.T) {
	book := &resultBook{}
	l := lane{tenant: 1, conn: 10, run: func(call laneCall) error {
		return call(func(ctx context.Context) error {
			fleet.NotePluginCall(ctx)
			return fmt.Errorf("store the health: %w", context.DeadlineExceeded)
		})
	}}

	_ = runLanes(t.Context(), []lane{l}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, book)

	assert.Equal(t, []bool{false}, book.results)
}

// A plugin call that failed is a failure of the part.
func TestRunLanes_should_count_a_plugin_call_that_failed(t *testing.T) {
	book := &resultBook{}

	_ = runLanes(t.Context(), []lane{failing(1, 10)}, laneSettings{workers: 1, callTimeout: time.Second, calls: 100}, book)

	assert.Equal(t, []bool{true}, book.results)
}
