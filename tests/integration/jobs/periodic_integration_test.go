//go:build integration

package jobs_test

import (
	"context"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/jobs"
)

// The scheduler inserts a job on each interval, also while an earlier run
// waits for its next try.
func TestPeriodicJobs_should_have_one_open_run_of_each_kind(t *testing.T) {
	_, raw := startJobsDB(t)
	client, err := river.NewClient(riverpgxv5.New(raw), &river.Config{})
	require.NoError(t, err)
	ctx := context.Background()
	for _, r := range jobs.PeriodicRegistrations() {
		if r.Args.Kind() == jobs.RelayNodeProbeKind {
			continue // it does not try again, so its runs do not pile up
		}
		for range 3 {
			_, err := client.Insert(ctx, r.Args, r.InsertOpts())
			require.NoError(t, err)
		}
	}

	var most int
	require.NoError(t, raw.QueryRow(ctx, `SELECT max(n) FROM (
		SELECT count(*) AS n FROM river_job WHERE finalized_at IS NULL GROUP BY kind) k`).Scan(&most))
	assert.Equal(t, 1, most)
}
