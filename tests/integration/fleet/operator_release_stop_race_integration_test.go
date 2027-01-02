//go:build integration

package fleet_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// Two releases at once of a row whose last stop works: both read the row
// live, both stops reach the plugin, and the two release writes wait for a
// row lock that the test holds. The second release finds the row ended and
// answers not found, with no second audit row.
func TestOperatorRelease_two_releases_at_once_whose_stop_works_should_write_one_audit_row(t *testing.T) {
	// Arrange
	w := startReleaseWorld(t)
	c := w.create(t, "back")
	id := w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
	w.asOwner(t, `UPDATE game_server_allocations SET stop_failures = 3 WHERE id = $1`, id)
	ctx := context.Background()
	tx, err := w.owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `SELECT 1 FROM game_server_allocations WHERE id = $1 FOR UPDATE`, id)
	require.NoError(t, err)
	type result struct {
		reason fleet.ReleaseReason
		err    error
	}
	results := make(chan result, 2)

	// Act
	for range 2 {
		go func() {
			reason, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)
			results <- result{reason, err}
		}()
	}
	require.Eventually(t, func() bool {
		var n int
		err := w.owner.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%game_server_allocations%'`).Scan(&n)
		return err == nil && n == 2
	}, 60*time.Second, 20*time.Millisecond, "the two release writes did not wait for the row lock")
	require.NoError(t, tx.Rollback(ctx))
	got := []result{<-results, <-results}

	// Assert
	normal := 0
	for _, r := range got {
		if r.err == nil && r.reason == fleet.ReasonStoppedNormally {
			normal++
		}
	}
	var shutdownEvents int
	require.NoError(t, w.owner.QueryRow(ctx,
		`SELECT count(*) FROM fleet_allocation_events WHERE allocation_id = $1 AND status = 'shutdown'`, id).Scan(&shutdownEvents))
	assert.Equal(t, []int{1, 1, 1}, []int{normal, w.auditRows(t, "fleet.deallocate.manual", id), shutdownEvents}, "results: %+v", got)
}
