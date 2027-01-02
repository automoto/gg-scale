//go:build integration

package jobs_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/jobs"
)

// otherHost is a second server with the same database: its own manager,
// call slots and job settings, and no memory shared with the first.
func (w *connWorld) otherHost() *fleet.Manager {
	backends := map[string]fleet.Backend{"plugin:fakeconn": w.cluster}
	return fleet.NewManager(fleet.NewPostgresStore(w.pool), fleet.NewPostgresFleetStore(w.pool, nil), nil, fleet.ManagerOptions{
		ProjectBackends: backends, Connections: w.conns, Grants: w.authz,
	})
}

func (w *connWorld) sweepOn(t *testing.T, m *fleet.Manager, o jobs.FleetConnectionOptions) error {
	t.Helper()
	if o.Grants == nil {
		o.Grants = w.authz
	}
	return jobs.SweepFleetWith(t.Context(), w.pool, m, 0, withLimits(o))
}

// turnColumns returns which job failure columns of conn are set: stop,
// reconcile, probe.
func (w *connWorld) turnColumns(t *testing.T, conn int64) []bool {
	t.Helper()
	var stop, reconcile, probe bool
	require.NoError(t, w.raw.QueryRow(t.Context(), `SELECT job_stop_failed_at IS NOT NULL, job_reconcile_failed_at IS NOT NULL,
		job_probe_failed_at IS NOT NULL FROM fleet_connections WHERE id = $1`, conn).Scan(&stop, &reconcile, &probe))
	return []bool{stop, reconcile, probe}
}

// eightHangingTenants adds eight tenants with a connection each that does
// not answer, and a healthy tenant whose connection has a row of a server
// that is gone. It returns the hanging connections and that row.
func eightHangingTenants(t *testing.T, w *connWorld) ([]int64, int64) {
	t.Helper()
	w.cluster.hang = map[int64]bool{}
	var hanging []int64
	for i := range 8 {
		tenant, project := w.otherTenant(t, fmt.Sprintf("hanging-%d", i))
		c := w.connectionOf(t, tenant, project, fmt.Sprintf("hanging-%d", i))
		w.rowOf(t, tenant, project, c, "ready", fmt.Sprintf("ref-h%d", i), false)
		w.cluster.hang[c] = true
		hanging = append(hanging, c)
	}
	yTenant, yProject := w.otherTenant(t, "tenant-y")
	y := w.connectionOf(t, yTenant, yProject, "y")
	return hanging, w.rowOf(t, yTenant, yProject, y, "ready", "ref-y", true)
}

// The bound of .env.example at the default ratio (eight workers, a call
// timeout of half of the part): eight hanging connections of other tenants
// can hold every worker of a run, and each is recorded in the database, also
// when the end of the part cuts its call. In the next run, on another host,
// the healthy tenant comes first.
func TestSweepConnections_should_serve_a_healthy_tenant_behind_eight_hanging_tenants_in_the_next_run_on_any_host(t *testing.T) {
	for name, callTimeout := range map[string]time.Duration{
		"default ratio":        time.Second,
		"largest call timeout": 2 * time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			w := newConnWorld(t)
			hanging, gone := eightHangingTenants(t, w)
			opts := jobs.FleetConnectionOptions{Connections: w.admin, Budget: 6 * time.Second, StopsPerRun: 20, ProbesPerRun: 20, Workers: 8, CallTimeout: callTimeout}
			_ = w.sweepOn(t, w.manager, opts)
			recorded := 0
			for _, c := range hanging {
				if w.turnColumns(t, c)[1] {
					recorded++
				}
			}
			servedFirst := w.released(t, gone)

			_ = w.sweepOn(t, w.otherHost(), opts)

			assert.Equal(t, []any{8, true}, []any{recorded, w.released(t, gone)}, "served in the first run: %v", servedFirst)
		})
	}
}

// One tenant gets at most half of the workers while another tenant waits:
// eight connections of a tenant that hang to the end of the part hold two of
// four workers, and each row of the other tenant ends in the same run.
func TestSweepConnections_should_keep_half_of_the_workers_for_the_other_tenants(t *testing.T) {
	w := newConnWorld(t)
	w.cluster.hang = map[int64]bool{}
	for i := range 8 {
		c := w.connection(t, fmt.Sprintf("hanging-%d", i))
		w.row(t, c, "ready", fmt.Sprintf("ref-%d", i), false)
		w.cluster.hang[c] = true
	}
	yTenant, yProject := w.otherTenant(t, "tenant-y")
	var gone []int64
	for i := range 4 {
		y := w.connectionOf(t, yTenant, yProject, fmt.Sprintf("y-%d", i))
		gone = append(gone, w.rowOf(t, yTenant, yProject, y, "ready", fmt.Sprintf("ref-y%d", i), true))
		// Tried recently, so the hanging tenant comes first in the run.
		w.exec(t, `UPDATE fleet_connections SET job_attempted_at = now() WHERE id = $1`, y)
	}
	// The stop part has no work, so the reconcile part runs from the start to
	// two thirds of the budget. The call timeout is longer, so a hanging call
	// holds its worker to the end of the part.
	opts := jobs.FleetConnectionOptions{Budget: 6 * time.Second, StopsPerRun: 20, Workers: 4, CallTimeout: 5 * time.Second}

	_ = w.sweep(t, opts)

	var released []bool
	for _, id := range gone {
		released = append(released, w.released(t, id))
	}
	assert.Equal(t, []bool{true, true, true, true}, released)
}

// FLEET_CONNECTION_STOPS_PER_RUN is the limit of all connections together.
func TestStopRevokedConnections_should_make_at_most_the_stops_of_the_run_over_all_connections(t *testing.T) {
	w := newConnWorld(t)
	var conns []int64
	for i := range 5 {
		c := w.connection(t, fmt.Sprintf("own-%d", i))
		for j := range 3 {
			w.row(t, c, "ready", fmt.Sprintf("ref-%d-%d", i, j), false)
		}
		conns = append(conns, c)
	}
	w.revoke(t)

	_ = w.sweep(t, jobs.FleetConnectionOptions{Budget: 6 * time.Second, StopsPerRun: 4, Workers: 2, CallTimeout: time.Second})

	stops := 0
	for _, c := range conns {
		stops += w.cluster.stops(c)
	}
	assert.Equal(t, 4, stops)
}

// A failed row of a project whose grant is off gets one stop in a run: the
// reconcile does not stop it again after the stop part.
func TestSweepConnections_should_stop_each_row_once_in_a_run(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	w.row(t, c, "failed", "ref-f", false)
	w.cluster.stopErrRef = map[string]bool{"ref-f": true}
	w.revoke(t)

	_ = w.sweep(t, hangOptions(w))

	assert.Equal(t, 1, w.cluster.stops(c))
}

// The failure of one part stays after another part works on the same
// connection, and a later call of that part that works ends it.
func TestSweepConnections_should_keep_the_failure_of_each_part_in_the_database(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	w.row(t, c, "ready", "ref-a", false)
	w.cluster.listErr = fleet.ErrConnectionPlugin
	opts := jobs.FleetConnectionOptions{Connections: w.admin, Budget: 6 * time.Second, StopsPerRun: 20, ProbesPerRun: 20, Workers: 4, CallTimeout: time.Second}
	_ = w.sweep(t, opts)
	afterFailure := w.turnColumns(t, c)
	w.cluster.mu.Lock()
	w.cluster.listErr = nil
	w.cluster.mu.Unlock()

	_ = w.sweep(t, opts)

	assert.Equal(t, [][]bool{{false, true, false}, {false, false, false}}, [][]bool{afterFailure, w.turnColumns(t, c)})
}

// A probe whose test does not pass is a failure of the probe part.
func TestProbeConnections_should_record_a_test_that_did_not_pass_as_a_failure(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	w.cluster.testFail = true

	_ = w.sweep(t, jobs.FleetConnectionOptions{Connections: w.admin, Budget: 6 * time.Second, ProbesPerRun: 20, Workers: 4, CallTimeout: time.Second})

	assert.Equal(t, []any{[]bool{false, false, true}, "unreachable"}, []any{w.turnColumns(t, c), w.health(t, c)})
}
