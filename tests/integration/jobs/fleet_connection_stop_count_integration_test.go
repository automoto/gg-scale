//go:build integration

package jobs_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/jobs"
)

// Four hanging connections of a project whose grant is off, two workers, a
// call timeout a bit above half of the part. The first two lanes time out on
// their own, the next two start later and the end of the part cuts them.
// Each hanging row gets counted failed stops over the runs, so the operator
// release can reach FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS for each.
func TestStopRevokedConnections_should_count_the_failed_stops_of_every_hanging_row(t *testing.T) {
	w := newConnWorld(t)
	w.cluster.hang = map[int64]bool{}
	var rows []int64
	for i := range 4 {
		c := w.connection(t, fmt.Sprintf("hang-%d", i))
		rows = append(rows, w.row(t, c, "ready", fmt.Sprintf("ref-%d", i), false))
		w.cluster.hang[c] = true
	}
	w.revoke(t)
	opts := jobs.FleetConnectionOptions{Budget: 6 * time.Second, StopsPerRun: 20, Workers: 2, CallTimeout: 1200 * time.Millisecond}

	for range 4 {
		_ = w.sweep(t, opts)
	}

	zero := 0
	var counts []int64
	for _, id := range rows {
		n := w.scalar(t, `SELECT stop_failures FROM game_server_allocations WHERE id = $1`, id)
		counts = append(counts, n)
		if n == 0 {
			zero++
		}
	}
	assert.Equal(t, 0, zero, "failed stop counts: %v", counts)
}

// At the largest call timeout that the config allows (one third of the
// budget, so the length of a part) the end of the part always cuts a hanging
// stop. The stop reached the plugin, so it is counted.
func TestStopRevokedConnections_should_count_a_hanging_stop_at_the_largest_call_timeout(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "hang")
	row := w.row(t, c, "ready", "ref-h", false)
	w.cluster.hang = map[int64]bool{c: true}
	w.revoke(t)
	opts := jobs.FleetConnectionOptions{Budget: 6 * time.Second, StopsPerRun: 20, Workers: 2, CallTimeout: 2 * time.Second}

	for range 2 {
		_ = w.sweep(t, opts)
	}

	assert.Equal(t, int64(2), w.scalar(t, `SELECT stop_failures FROM game_server_allocations WHERE id = $1`, row))
}
