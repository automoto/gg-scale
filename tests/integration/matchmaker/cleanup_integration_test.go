//go:build integration

// e2e:bucket b

package matchmaker_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/party"
)

type cleanupWorld struct {
	pool            *pgxpool.Pool
	app             *db.Pool
	ctx             context.Context // tenant scope
	tenant, project int64
	queue           *matchmaker.PGQueue
}

func newCleanupWorld(t *testing.T) *cleanupWorld {
	t.Helper()
	pool := startMigratedDB(t)
	tenantID, projectID, _ := seedTenantProjectPlayer(t, pool, "cleanup", "unused")
	app := db.NewPool(pool)
	return &cleanupWorld{
		pool: pool, app: app, ctx: db.WithTenant(context.Background(), tenantID),
		tenant: tenantID, project: projectID, queue: matchmaker.NewPGQueue(app),
	}
}

func (w *cleanupWorld) player(t *testing.T, name string) int64 {
	t.Helper()
	_, _, id := seedTenantProjectPlayerInto(t, w.pool, w.tenant, w.project, name)
	return id
}

func (w *cleanupWorld) fleet(t *testing.T) int64 {
	t.Helper()
	var id int64
	require.NoError(t, w.pool.QueryRow(w.ctx,
		`INSERT INTO fleets (tenant_id, project_id, name, backend, config)
		 VALUES ($1, $2, 'f', 'fake', '{}') RETURNING id`, w.tenant, w.project).Scan(&id))
	return id
}

// enqueue adds a ticket and makes it age old.
func (w *cleanupWorld) enqueue(t *testing.T, player int64, age time.Duration, req matchmaker.EnqueueRequest) int64 {
	t.Helper()
	req.TenantID, req.ProjectID, req.PlayerID = w.tenant, w.project, player
	ticket, err := w.queue.Enqueue(w.ctx, req)
	require.NoError(t, err)
	for _, q := range []string{
		`UPDATE matchmaking_tickets SET created_at = now() - make_interval(secs => $2) WHERE id = $1`,
		`UPDATE matchmaking_entries SET created_at = now() - make_interval(secs => $2)
		 WHERE id = (SELECT entry_id FROM matchmaking_tickets WHERE id = $1)`,
	} {
		_, err = w.pool.Exec(w.ctx, q, ticket.ID, age.Seconds())
		require.NoError(t, err)
	}
	return ticket.ID
}

func (w *cleanupWorld) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(w.ctx, sql, args...).Scan(&n))
	return n
}

func duo(mode string) matchmaker.EnqueueRequest {
	return matchmaker.EnqueueRequest{Mode: matchmaker.ModeMatchOnly, GameMode: mode, MinCount: 2, MaxCount: 2}
}

// stuckReleaser cannot release the allocation stuck: the backend either
// answers with an error or gives no answer. It releases the others.
type stuckReleaser struct {
	mu       sync.Mutex
	stuck    int64
	hang     bool
	released []int64
}

func (r *stuckReleaser) Deallocate(ctx context.Context, id fleet.AllocationID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if int64(id) != r.stuck {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.released = append(r.released, int64(id))
		return nil
	}
	if r.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return errors.New("backend error")
}

// The job has 1 minute (the River default) and each release has 30 s, so two
// releases without an answer use all of it. Here the job has 1 s and one
// release without an answer uses all of it.
func TestSweepMatchmakerRecords_a_release_without_an_answer_should_not_stop_the_cleanup(t *testing.T) {
	for _, tc := range []struct {
		name string
		hang bool
	}{{"backend answers with an error", false}, {"backend gives no answer", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCleanupWorld(t)
			fleetID := w.fleet(t)
			var ids []int64
			for _, m := range []string{"old", "new"} {
				var id int64
				require.NoError(t, w.pool.QueryRow(w.ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status)
					VALUES ($1, $2, $3, 'fake', 'allocated') RETURNING id`, w.tenant, w.project, fleetID).Scan(&id))
				age := map[string]string{"old": "2 hours", "new": "1 hour"}[m]
				_, err := w.pool.Exec(w.ctx, `INSERT INTO matchmaker_matches (id, tenant_id, project_id, mode, fleet_id, roster, expires_at, allocation_id, created_at)
					VALUES ($1, $2, $3, 'fleet_allocation', $4, '[]', now() - $5::text::interval, $6, now() - interval '1 day')`, m, w.tenant, w.project, fleetID, age, id)
				require.NoError(t, err)
				ids = append(ids, id)
			}
			w.enqueue(t, w.player(t, "p"), 0, duo("m"))
			_, err := w.pool.Exec(w.ctx, `UPDATE matchmaking_tickets SET status = 'cancelled', created_at = now() - interval '30 days'`)
			require.NoError(t, err)
			releaser := &stuckReleaser{stuck: ids[0], hang: tc.hang}

			for range 3 { // three runs of the job
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				assert.Error(t, jobs.SweepMatchmakerRecords(ctx, w.app, releaser))
				cancel()
			}

			assert.Equal(t, []any{[]int64{ids[1]}, 0}, []any{releaser.released, w.count(t, `SELECT count(*) FROM matchmaking_tickets`)},
				"the other server is released and the old ticket is deleted")
		})
	}
}

type panickingReleaser struct{}

func (panickingReleaser) Deallocate(context.Context, fleet.AllocationID) error { panic("backend") }

// River catches a panic only in the goroutine of the job.
func TestSweepMatchmakerRecords_should_return_an_error_when_a_backend_panics(t *testing.T) {
	w := newCleanupWorld(t)
	fleetID := w.fleet(t)
	_, err := w.pool.Exec(w.ctx, `WITH a AS (INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status)
			VALUES ($1, $2, $3, 'fake', 'allocated') RETURNING id)
		INSERT INTO matchmaker_matches (id, tenant_id, project_id, mode, fleet_id, roster, expires_at, allocation_id)
		SELECT 'm', $1, $2, 'fleet_allocation', $3, '[]', now() - interval '1 hour', id FROM a`, w.tenant, w.project, fleetID)
	require.NoError(t, err)

	err = jobs.SweepMatchmakerRecords(context.Background(), w.app, panickingReleaser{})

	assert.ErrorContains(t, err, "panic: backend")
}

type fixedSessions struct{ err error }

func (s fixedSessions) CreateMatchSession(context.Context, int64, string, []int64) (string, string, error) {
	return "gs_x", "CODE", s.err
}

func TestWorker_capacity_retries_should_not_leave_a_row_each(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"session is made", nil}, {"project is at its session limit", matchmaker.ErrCapacity}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCleanupWorld(t)
			for i := range 2 {
				w.enqueue(t, w.player(t, fmt.Sprintf("p%d", i)), 0, matchmaker.EnqueueRequest{Mode: matchmaker.ModeGameSession, MinCount: 2, MaxCount: 2})
			}
			worker := matchmaker.NewWorker(w.queue, nil, nil, matchmaker.WorkerConfig{Sessions: fixedSessions{tc.err}})

			for range 20 {
				require.NoError(t, worker.Tick(context.Background()))
			}

			assert.LessOrEqual(t, w.count(t, `SELECT count(*) FROM matchmaking_resolutions`), 1)
		})
	}
}

func TestSweepMatchmakerRecords_dead_rows_should_not_delay_a_real_orphan(t *testing.T) {
	for _, dead := range []int{50, 1500} {
		t.Run(fmt.Sprintf("dead_rows_%d", dead), func(t *testing.T) {
			w := newCleanupWorld(t)
			fleetID := w.fleet(t)
			_, err := w.pool.Exec(w.ctx, `INSERT INTO matchmaking_resolutions (id, tenant_id, project_id, expires_at, next_attempt_at)
				SELECT 'mm_dead' || g, $1, $2, now() - interval '2 hours', now() - interval '26 hours' FROM generate_series(1, $3) g`, w.tenant, w.project, dead)
			require.NoError(t, err)
			_, err = w.pool.Exec(w.ctx, `INSERT INTO matchmaking_resolutions (id, tenant_id, project_id, expires_at, next_attempt_at)
				VALUES ('mm_orphan', $1, $2, now() - interval '1 hour', now() - interval '25 hours')`, w.tenant, w.project)
			require.NoError(t, err)
			_, err = w.pool.Exec(w.ctx, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, status, metadata)
				VALUES ($1, $2, $3, 'fake', 'ready', '{"ggscale.dev/resolution-id":"mm_orphan"}')`, w.tenant, w.project, fleetID)
			require.NoError(t, err)
			alloc := &allocatorRecorder{pool: w.pool}

			for range 12 { // twelve hourly runs
				require.NoError(t, jobs.SweepMatchmakerRecords(context.Background(), w.app, alloc))
			}

			assert.Equal(t, int64(1), alloc.deallocated.Load())
		})
	}
}

func TestParty_heartbeat_should_not_fail_when_another_member_changes_ready(t *testing.T) {
	for _, toggle := range []bool{false, true} {
		t.Run(fmt.Sprintf("other_member_toggles_%v", toggle), func(t *testing.T) {
			f := newTwoMemberParty(t, "presence")
			seen := f.party.Version
			if toggle {
				_, err := f.store.Ready(f.ctx, f.project, f.party.ID, f.friend, seen, true, party.Member{})
				require.NoError(t, err)
			}

			_, err := f.store.Heartbeat(f.ctx, f.project, f.party.ID, f.leader)

			assert.NoError(t, err)
		})
	}
}

// A member who changes ready quickly must not be able to stay in the party
// against the will of the leader.
func TestParty_leader_should_remove_a_member_who_changes_ready(t *testing.T) {
	f := newTwoMemberParty(t, "kick")
	_, err := f.store.Ready(f.ctx, f.project, f.party.ID, f.friend, f.party.Version, true, party.Member{})
	require.NoError(t, err)

	p, err := f.store.Remove(f.ctx, f.project, f.party.ID, f.leader, f.friend, false)

	require.NoError(t, err)
	assert.Len(t, p.Members, 1)
}

func TestPGQueue_EndResolution(t *testing.T) {
	for name, withServerRow := range map[string]bool{
		"should delete the row when the start left nothing": false,
		"should keep the row when an allocation has its ID": true,
	} {
		t.Run(name, func(t *testing.T) {
			w := newCleanupWorld(t)
			m := &matchmaker.Match{ID: "mm_end", TenantID: w.tenant, ProjectID: w.project, ExpiresAt: time.Now().Add(time.Hour)}
			require.NoError(t, w.queue.BeginResolution(w.ctx, m))
			want := 0
			if withServerRow {
				want = 1
				_, _, err := fleet.NewPostgresStore(w.app).InsertPending(w.ctx, fleet.AllocationRequest{
					TenantID: w.tenant, ProjectID: w.project, FleetID: w.fleet(t),
					Labels: map[string]string{"ggscale.dev/resolution-id": m.ID},
				}, "fake", nil)
				require.NoError(t, err)
			}

			require.NoError(t, w.queue.EndResolution(w.ctx, m))

			assert.Equal(t, want, w.count(t, `SELECT count(*) FROM matchmaking_resolutions`))
		})
	}
}
