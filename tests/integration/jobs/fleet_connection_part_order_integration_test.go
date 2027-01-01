//go:build integration

package jobs_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/jobs"
)

// Each part has its own order: a failed probe does not put the stops of the
// connection after the others.
func TestStopRevokedConnections_should_not_order_by_the_failure_of_the_probe_part(t *testing.T) {
	w := newConnWorld(t)
	x := w.connection(t, "x")
	y := w.connection(t, "y")
	for _, conn := range []int64{x, y} {
		w.row(t, conn, "ready", fmt.Sprintf("ref-%d-1", conn), false)
		w.row(t, conn, "ready", fmt.Sprintf("ref-%d-2", conn), false)
	}
	w.exec(t, `UPDATE fleet_connections SET job_probe_failed_at = now(), job_attempted_at = now() - interval '10 minutes' WHERE id = $1`, x)
	w.exec(t, `UPDATE fleet_connections SET job_attempted_at = now() WHERE id = $1`, y)
	w.revoke(t)

	_ = w.sweep(t, jobs.FleetConnectionOptions{Budget: 6 * time.Second, StopsPerRun: 2, Workers: 1, CallTimeout: time.Second})

	assert.Equal(t, []int{2, 0}, []int{w.cluster.stops(x), w.cluster.stops(y)})
}
