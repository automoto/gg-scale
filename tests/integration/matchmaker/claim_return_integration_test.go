//go:build integration

// e2e:bucket b

package matchmaker_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/party"
)

// Workers of several hosts claim one bucket and return what they claimed. No
// lock is forced. It also counts the claims that hold a part of a party.
func TestMatchmaker_workers_that_claim_and_return_one_bucket_should_not_deadlock(t *testing.T) {
	const parties, size, workers = 60, 2, 8
	pool := startMigratedDB(t)
	ctx := context.Background()
	tenantID, projectID, _ := seedTenantProjectPlayer(t, pool, "partial", "first")
	_, err := pool.Exec(ctx, `INSERT INTO project_players(tenant_id,project_id,external_id)
 SELECT $1,$2,'m'||g FROM generate_series(1,$3::int) g`, tenantID, projectID, parties*size)
	require.NoError(t, err)
	tctx := db.WithTenant(ctx, tenantID)
	store := party.NewStore(db.NewPool(pool))
	rows, err := pool.Query(ctx, `SELECT id FROM project_players WHERE external_id LIKE 'm%' ORDER BY id`)
	require.NoError(t, err)
	var players []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		players = append(players, id)
	}
	require.NoError(t, rows.Err())
	for i := range parties {
		leader, friend := players[i*size], players[i*size+1]
		p, err := store.Create(tctx, projectID, leader, party.Settings{Mode: "match_only", MinCount: 8, MaxCount: 8, CountMultiple: 1})
		require.NoError(t, err)
		code, err := store.CreateCode(tctx, projectID, p.ID, leader, p.Version, 1)
		require.NoError(t, err)
		p, err = store.JoinCode(tctx, projectID, friend, code.Code, fmt.Sprintf("10.0.0.%d", i))
		require.NoError(t, err)
		for _, m := range []int64{leader, friend} {
			p, err = store.Ready(tctx, projectID, p.ID, m, p.Version, true, party.Member{})
			require.NoError(t, err)
		}
		_, err = store.Queue(tctx, projectID, p.ID, leader, p.Version, "q", "", 10*time.Minute)
		require.NoError(t, err)
	}

	bucket := matchmaker.Bucket{TenantID: tenantID, ProjectID: projectID, Mode: matchmaker.ModeMatchOnly}
	var claims, partial, failed atomic.Int64
	deadline := time.Now().Add(8 * time.Second)
	var wg sync.WaitGroup
	for range workers {
		q := matchmaker.NewPGQueue(db.NewPool(pool))
		wg.Go(func() {
			for time.Now().Before(deadline) {
				claim, err := q.ClaimBucket(ctx, bucket, 128, time.Minute)
				if err != nil {
					t.Logf("claim: %v", err)
					failed.Add(1)
					continue
				}
				if claim == nil {
					continue
				}
				claims.Add(1)
				perEntry := map[int64]int{}
				for _, tk := range claim.Tickets {
					perEntry[tk.EntryID]++
				}
				for _, n := range perEntry {
					if n != size {
						partial.Add(1)
						break
					}
				}
				if err := q.ReturnUnmatched(ctx, claim); err != nil {
					t.Logf("return: %v", err)
					failed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	var stranded int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM matchmaking_tickets WHERE status='queued' AND claim_id IS NOT NULL`).Scan(&stranded))
	t.Logf("claims %d, claims with a part of a party %d, errors %d, tickets that no worker can claim at the end %d of %d", claims.Load(), partial.Load(), failed.Load(), stranded, parties*size)

	require.NotZero(t, claims.Load())
	assert.Zero(t, partial.Load())
	assert.Zero(t, failed.Load())
}
