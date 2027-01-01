//go:build integration

package jobs_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/jobs"
)

// The removal of dedicated_servers alone refuses new starts and stops no
// running server: the owner decides about the running servers.
func TestSweepConnections_should_keep_a_running_server_when_only_dedicated_servers_is_off(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	a := w.row(t, c, "ready", "ref-a", false)
	w.exec(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, 'dedicated_servers', false, 'set by the test')`, w.tenant)

	for range 2 {
		_ = w.sweep(t, jobs.FleetConnectionOptions{Connections: w.admin, Budget: 6 * time.Second, StopsPerRun: 20, ProbesPerRun: 20, Workers: 4, CallTimeout: time.Second})
	}

	assert.Equal(t, []any{false, 0}, []any{w.released(t, a), w.cluster.stops(c)})
}
