//go:build integration

package jobs_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/jobs"
)

// Four hanging connections, two workers, the call timeout as long as the
// part (the largest that the config allows), six runs. Each run the end of
// the part cuts the two lanes that started. With rotation every row is
// counted in turn, so each count reaches 2 or more (the set number of failed
// stops that the operator release needs grows with the runs for every row,
// not only for the first ones).
func TestFleetConnections_should_rotate_the_counted_stops_at_the_largest_call_timeout(t *testing.T) {
	w := newConnWorld(t)
	w.cluster.hang = map[int64]bool{}
	var rows []int64
	for i := range 4 {
		c := w.connection(t, fmt.Sprintf("hang-%d", i))
		rows = append(rows, w.row(t, c, "ready", fmt.Sprintf("ref-%d", i), false))
		w.cluster.hang[c] = true
	}
	w.revoke(t)
	opts := jobs.FleetConnectionOptions{Budget: 3 * time.Second, StopsPerRun: 20, Workers: 2, CallTimeout: time.Second}

	for range 6 {
		_ = w.sweep(t, opts)
	}

	var counts []int64
	lowest := int64(1000)
	for _, id := range rows {
		n := w.scalar(t, `SELECT stop_failures FROM game_server_allocations WHERE id = $1`, id)
		counts = append(counts, n)
		lowest = min(lowest, n)
	}
	assert.GreaterOrEqual(t, lowest, int64(2), "failed stop counts: %v", counts)
}
