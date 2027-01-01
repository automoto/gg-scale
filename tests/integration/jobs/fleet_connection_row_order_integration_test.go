//go:build integration

package jobs_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/jobs"
)

// A row whose state call keeps failing moves back in the rows of its
// connection, so the row behind it is ended in a later run also when each
// lane has only two calls (a list and one row).
func TestReconcileConnections_should_not_let_a_row_with_a_failing_state_call_starve_the_next_row(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	w.row(t, c, "ready", "ref-a", true) // gone from the list; its state call fails
	pending := w.row(t, c, "pending", "", false)
	for i := range 10 {
		o := w.connection(t, fmt.Sprintf("other-%d", i))
		w.row(t, o, "ready", fmt.Sprintf("ref-o%d", i), false) // running: only the list call
	}
	w.cluster.statusErr = fleet.ErrConnectionPermissions
	opts := jobs.FleetConnectionOptions{Budget: 6 * time.Second, StopsPerRun: 20, Workers: 8, CallTimeout: time.Second}

	for range 4 {
		_ = w.sweep(t, opts)
	}

	assert.True(t, w.released(t, pending), "calls: %v", w.cluster.called())
}
