//go:build integration

// e2e:bucket b

package matchmaker_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/matchmaker"
)

const matchedSQL = `SELECT count(*) FROM matchmaking_tickets WHERE status = 'matched'`

// junkBuckets adds n buckets to the tenant of w. Each has two tickets that do
// not match, and its own game_mode, which is free text from the player.
func (w *cleanupWorld) junkBuckets(t *testing.T, n int) {
	t.Helper()
	_, err := w.pool.Exec(w.ctx, `WITH p AS (
			INSERT INTO project_players (tenant_id, project_id, external_id)
			SELECT $1, $2, 'junk' || g FROM generate_series(1, 2 * $3::int) g RETURNING id, external_id)
		INSERT INTO matchmaking_tickets (tenant_id, project_id, player_id, mode, game_mode, region, min_count, max_count)
		SELECT $1, $2, id, 'match_only', 'junk' || substr(external_id, 5)::int / 2, 'r' || id, 2, 2 FROM p`, w.tenant, w.project, n)
	require.NoError(t, err)
	_, err = w.pool.Exec(context.Background(), `ANALYZE`)
	require.NoError(t, err)
}

// The players of a second tenant wait in the queue. They need the periodic
// drain, because no NOTIFY comes after the worker starts.
func TestWorker_buckets_of_one_tenant_should_not_starve_another_tenant(t *testing.T) {
	for _, junk := range []int{100, 4000} {
		t.Run(fmt.Sprintf("junk_buckets_%d", junk), func(t *testing.T) {
			w := newCleanupWorld(t)
			w.junkBuckets(t, junk)
			tenant2, project2, a := seedTenantProjectPlayer(t, w.pool, "second", "a")
			_, _, b := seedTenantProjectPlayerInto(t, w.pool, tenant2, project2, "b")
			for _, id := range []int64{a, b} {
				_, err := w.queue.Enqueue(db.WithTenant(context.Background(), tenant2), matchmaker.EnqueueRequest{
					TenantID: tenant2, ProjectID: project2, PlayerID: id, Mode: matchmaker.ModeMatchOnly, MinCount: 2, MaxCount: 2,
				})
				require.NoError(t, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
			defer cancel()
			done := make(chan struct{})
			// The default interval of 5 s: five drains.
			go func() {
				matchmaker.NewWorker(w.queue, nil, nil, matchmaker.WorkerConfig{}).Run(ctx)
				close(done)
			}()

			matched := 0
			for matched < 2 && ctx.Err() == nil {
				matched = w.count(t, matchedSQL)
				time.Sleep(100 * time.Millisecond)
			}
			cancel()
			<-done

			assert.Equal(t, 2, matched)
		})
	}
}

func TestWorker_should_reach_tickets_behind_a_full_claim_batch(t *testing.T) {
	for _, stuck := range []int{126, 128} {
		t.Run(fmt.Sprintf("stuck_%d", stuck), func(t *testing.T) {
			w := newCleanupWorld(t)
			for i := range stuck {
				req := duo("m")
				req.Region = fmt.Sprintf("r%d", i) // pinned: no partner in this region
				w.enqueue(t, w.player(t, fmt.Sprintf("s%d", i)), 5*time.Minute, req)
			}
			for i := range 2 {
				req := duo("m")
				req.Region = "eu"
				w.enqueue(t, w.player(t, fmt.Sprintf("p%d", i)), 2*time.Minute, req)
			}
			worker := matchmaker.NewWorker(w.queue, nil, nil, matchmaker.WorkerConfig{})

			for range 5 {
				require.NoError(t, worker.Tick(context.Background()))
			}

			assert.Equal(t, 2, w.count(t, matchedSQL))
		})
	}
}

type cancellingAllocator struct {
	cancel context.CancelFunc // nil: the backend only fails
}

func (a cancellingAllocator) Allocate(ctx context.Context, _ fleet.AllocationRequest) (*fleet.Allocation, error) {
	if a.cancel != nil {
		a.cancel()
		return nil, ctx.Err()
	}
	return nil, errors.New("backend error")
}

func (cancellingAllocator) Deallocate(context.Context, fleet.AllocationID) error { return nil }

func TestWorker_shutdown_should_give_the_claim_back(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown_%v", shutdown), func(t *testing.T) {
			w := newCleanupWorld(t)
			w.enqueue(t, w.player(t, "p"), 0, matchmaker.EnqueueRequest{Mode: matchmaker.ModeFleetAllocation, FleetID: w.fleet(t), Region: "eu"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			alloc := cancellingAllocator{}
			if shutdown {
				alloc.cancel = cancel
			}

			_ = matchmaker.NewWorker(w.queue, alloc, nil, matchmaker.WorkerConfig{}).Tick(ctx)

			assert.Zero(t, w.count(t, `SELECT count(*) FROM matchmaking_tickets WHERE claim_id IS NOT NULL`))
			wantAttempts := 1
			if shutdown {
				wantAttempts = 0
			}
			assert.Equal(t, wantAttempts, w.count(t, `SELECT allocation_attempts FROM matchmaking_tickets`))
		})
	}
}

// A project at its session limit gives its groups back. The pass must then
// end, and not take the same groups again and again.
func TestWorker_should_try_each_group_once_in_a_pass_when_there_is_no_room(t *testing.T) {
	w := newCleanupWorld(t)
	for i := range 130 {
		w.enqueue(t, w.player(t, fmt.Sprintf("p%d", i)), 0, matchmaker.EnqueueRequest{Mode: matchmaker.ModeGameSession, MinCount: 2, MaxCount: 2})
	}
	sessions := &countedSessions{}

	err := matchmaker.NewWorker(w.queue, nil, nil, matchmaker.WorkerConfig{Sessions: sessions}).Tick(context.Background())

	require.NoError(t, err)
	assert.LessOrEqual(t, sessions.calls, 65)
}

type countedSessions struct{ calls int }

func (s *countedSessions) CreateMatchSession(context.Context, int64, string, []int64) (string, string, error) {
	s.calls++
	return "", "", matchmaker.ErrCapacity
}

// countedQueue counts the tickets that a worker claims. A claim costs two writes
// for each ticket.
type countedQueue struct {
	*matchmaker.PGQueue
	claimed int
}

func (q *countedQueue) ClaimBucket(ctx context.Context, b matchmaker.Bucket, limit int, ttl time.Duration, only ...int64) (*matchmaker.Claim, error) {
	claim, err := q.PGQueue.ClaimBucket(ctx, b, limit, ttl, only...)
	if claim != nil {
		q.claimed += len(claim.Tickets)
	}
	return claim, err
}

// A pass starts with each new ticket, so tickets that fit no group must not cost
// a write in each pass.
func TestWorker_should_claim_only_the_tickets_of_a_group(t *testing.T) {
	for name, fitting := range map[string]int{"no group": 0, "one group behind the others": 2} {
		t.Run(name, func(t *testing.T) {
			w := newCleanupWorld(t)
			for i := range 130 {
				w.enqueue(t, w.player(t, fmt.Sprintf("p%d", i)), time.Minute, matchmaker.EnqueueRequest{
					Mode: matchmaker.ModeMatchOnly, MinCount: 2, MaxCount: 2, Query: "never:yes"})
			}
			for i := range fitting {
				w.enqueue(t, w.player(t, fmt.Sprintf("f%d", i)), 0, matchmaker.EnqueueRequest{
					Mode: matchmaker.ModeMatchOnly, MinCount: 2, MaxCount: 2, StringProperties: map[string]string{"never": "no"}})
			}
			queue := &countedQueue{PGQueue: w.queue}

			err := matchmaker.NewWorker(queue, nil, nil, matchmaker.WorkerConfig{}).Tick(context.Background())

			require.NoError(t, err)
			assert.Equal(t, []int{fitting, fitting}, []int{queue.claimed, w.count(t, matchedSQL)})
		})
	}
}

// stopAtBlockedCheck ends the context of the worker after the claim is written
// and before the check for blocked players.
type stopAtBlockedCheck struct{ stop context.CancelFunc }

func (s stopAtBlockedCheck) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "name: ListBlockedMatchmakerTickets") {
		s.stop()
	}
	return ctx
}
func (stopAtBlockedCheck) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestClaimBucket_should_give_the_claim_back_when_the_server_stops(t *testing.T) {
	w := newCleanupWorld(t)
	w.enqueue(t, w.player(t, "a"), 0, matchmaker.EnqueueRequest{Mode: matchmaker.ModeMatchOnly, MinCount: 2, MaxCount: 2})
	bucket := matchmaker.Bucket{TenantID: w.tenant, ProjectID: w.project, Mode: matchmaker.ModeMatchOnly}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := w.pool.Config().Copy()
	cfg.ConnConfig.Tracer = stopAtBlockedCheck{stop: cancel}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	defer pool.Close()

	_, err = matchmaker.NewPGQueue(db.NewPool(pool)).ClaimBucket(ctx, bucket, 128, time.Minute)

	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, w.count(t, `SELECT count(*) FROM matchmaking_tickets WHERE claim_id IS NOT NULL`))
}
