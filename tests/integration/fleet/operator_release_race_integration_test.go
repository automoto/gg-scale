//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

func (w releaseWorld) auditRows(t *testing.T, action string, id int64) int {
	t.Helper()
	var n int
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE action = $1 AND target = $2`, action, itoa(id)).Scan(&n))
	return n
}

// A second release of a row that the first release ended is not found: its
// stop finds the row ended and is no normal stop, and it writes no audit row.
func TestOperatorRelease_should_not_find_a_row_that_another_release_ended(t *testing.T) {
	w := startReleaseWorld(t)
	id := w.failingRow(t, 3)
	first, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)
	require.NoError(t, err)

	second, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	assert.Equal(t, []any{fleet.ReasonStopsFailing, fleet.ReleaseReason(""), true, 1, 0},
		[]any{first, second, errors.Is(err, fleet.ErrNotFound),
			w.auditRows(t, "fleet.allocation.operator_release", id), w.auditRows(t, "fleet.deallocate.manual", id)})
}

// Two releases at once: one releases the row, the other is not found, and
// there is one audit row.
func TestOperatorRelease_should_release_once_with_two_releases_at_once(t *testing.T) {
	w := startReleaseWorld(t)
	id := w.failingRow(t, 3)
	type result struct {
		reason fleet.ReleaseReason
		err    error
	}
	results := make(chan result, 2)

	for range 2 {
		go func() {
			reason, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)
			results <- result{reason, err}
		}()
	}
	got := []result{<-results, <-results}

	released, notFound := 0, 0
	for _, r := range got {
		if r.err == nil && r.reason == fleet.ReasonStopsFailing {
			released++
		}
		if errors.Is(r.err, fleet.ErrNotFound) {
			notFound++
		}
	}
	assert.Equal(t, []int{1, 1, 1, 0}, []int{released, notFound,
		w.auditRows(t, "fleet.allocation.operator_release", id), w.auditRows(t, "fleet.deallocate.manual", id)})
}
