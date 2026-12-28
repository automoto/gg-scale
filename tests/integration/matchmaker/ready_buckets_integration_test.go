//go:build integration

// e2e:bucket b

package matchmaker_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/matchmaker"
)

func TestListReadyBuckets_should_leave_out_a_bucket_with_too_few_players(t *testing.T) {
	pool := startMigratedDB(t)
	queue := matchmaker.NewPGQueue(db.NewPool(pool))
	tenantID, projectID, first := seedTenantProjectPlayer(t, pool, "ready", "first")
	enqueue := func(player int64, gameMode string, minCount int) {
		t.Helper()
		_, err := queue.Enqueue(db.WithTenant(context.Background(), tenantID), matchmaker.EnqueueRequest{
			TenantID: tenantID, ProjectID: projectID, PlayerID: player,
			Mode: matchmaker.ModeMatchOnly, GameMode: gameMode, MinCount: minCount, MaxCount: 4,
		})
		require.NoError(t, err)
	}
	player := func(name string) int64 {
		_, _, id := seedTenantProjectPlayerInto(t, pool, tenantID, projectID, name)
		return id
	}
	enqueue(first, "alone", 2)
	enqueue(player("a"), "pair", 2)
	enqueue(player("b"), "pair", 3)
	enqueue(player("c"), "solo", 1)

	buckets, err := queue.ListReadyBuckets(context.Background())

	require.NoError(t, err)
	var modes []string
	for _, b := range buckets {
		modes = append(modes, b.GameMode)
	}
	assert.Equal(t, []string{"pair", "solo"}, modes)
}
