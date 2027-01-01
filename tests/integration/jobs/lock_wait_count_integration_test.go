//go:build integration

package jobs_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// advisoryWaitsSQL counts the sessions of the test's own database that wait
// for an advisory lock. The server is shared, so the count must not see the
// databases of other tests.
const advisoryWaitsSQL = `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`

func TestAdvisoryWaitCount_should_not_count_a_wait_in_another_database(t *testing.T) {
	// Arrange: a session of one database waits for an advisory lock.
	ctx := context.Background()
	waiting, err := pgxpool.New(ctx, jobsPostgres.Database(t))
	require.NoError(t, err)
	t.Cleanup(waiting.Close)
	other, err := pgxpool.New(ctx, jobsPostgres.Database(t))
	require.NoError(t, err)
	t.Cleanup(other.Close)
	hold, err := waiting.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hold.Rollback(context.Background()) })
	_, err = hold.Exec(ctx, `SELECT pg_advisory_xact_lock(4242)`)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := waiting.Exec(ctx, `SELECT pg_advisory_lock(4242), pg_advisory_unlock(4242)`)
		done <- err
	}()
	require.Eventually(t, func() bool {
		var n int
		return waiting.QueryRow(ctx, advisoryWaitsSQL).Scan(&n) == nil && n == 1
	}, 20*time.Second, 10*time.Millisecond, "the second session did not wait")

	// Act
	var n int
	err = other.QueryRow(ctx, advisoryWaitsSQL).Scan(&n)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	require.NoError(t, hold.Rollback(ctx))
	require.NoError(t, <-done)
}
