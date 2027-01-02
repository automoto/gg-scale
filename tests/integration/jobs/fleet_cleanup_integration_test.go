//go:build integration

package jobs_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

// fakeCluster holds the running servers: reference -> label.
type fakeCluster struct {
	servers map[string]string
	hidden  string // runs, but the list does not have it
	listErr error
	stopErr error
}

func (c *fakeCluster) Name() string { return "fake" }

func (c *fakeCluster) Allocate(context.Context, *fleet.Connection, fleet.AllocationRequest) (*fleet.Allocation, error) {
	return nil, fleet.ErrCapacity
}

func (c *fakeCluster) Deallocate(_ context.Context, _ *fleet.Connection, _ fleet.AllocationID, ref string) error {
	if c.stopErr != nil {
		return c.stopErr
	}
	delete(c.servers, ref)
	return nil
}

func (c *fakeCluster) Status(_ context.Context, _ *fleet.Connection, _ fleet.AllocationID, ref string) (fleet.Status, error) {
	if _, ok := c.servers[ref]; ok {
		return fleet.StatusAllocated, nil
	}
	return fleet.StatusShutdown, nil
}

func (c *fakeCluster) Watch(context.Context, *fleet.Connection, fleet.AllocationID, string) (<-chan fleet.StatusUpdate, error) {
	return nil, fleet.ErrUnsupported
}

func (c *fakeCluster) HealthCheck(context.Context, *fleet.Connection) error { return nil }

func (c *fakeCluster) CleanupResolution(_ context.Context, _ *fleet.Connection, _ int64, id string, _ map[string]string) error {
	if c.stopErr != nil {
		return c.stopErr
	}
	maps.DeleteFunc(c.servers, func(_, label string) bool { return label == id })
	return nil
}

func (c *fakeCluster) ListServers(context.Context, *fleet.Connection) ([]fleet.RunningServer, error) {
	var out []fleet.RunningServer
	for ref, label := range c.servers {
		if ref != c.hidden {
			out = append(out, fleet.RunningServer{BackendRef: ref, Label: label, Status: fleet.StatusAllocated})
		}
	}
	return out, c.listErr
}

type fleetWorld struct {
	raw                    *pgxpool.Pool
	pool                   *db.Pool // the restricted role of the server
	tenant, project, fleet int64
	cluster                *fakeCluster
	manager                *fleet.Manager
}

func newFleetWorld(t *testing.T) *fleetWorld {
	t.Helper()
	_, raw := startJobsDB(t)
	cfg := raw.Config().Copy()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	app, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	w := &fleetWorld{raw: raw, pool: db.NewPool(app), cluster: &fakeCluster{servers: map[string]string{}}}
	w.tenant = w.scalar(t, `INSERT INTO tenants (name) VALUES ('fleet-cleanup') RETURNING id`)
	w.project = w.scalar(t, `INSERT INTO projects (tenant_id, name) VALUES ($1, 'game') RETURNING id`, w.tenant)
	w.fleet = w.scalar(t, `INSERT INTO fleets (tenant_id, project_id, name, backend) VALUES ($1, $2, 'f', 'fake') RETURNING id`, w.tenant, w.project)
	w.manager = fleet.NewManager(fleet.NewPostgresStore(w.pool), fleet.NewPostgresFleetStore(w.pool, nil), w.cluster, fleet.ManagerOptions{Grants: testgrants.Allow{}})
	return w
}

func (w *fleetWorld) scalar(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, w.raw.QueryRow(t.Context(), sql, args...).Scan(&n))
	return n
}

// row adds an allocation of the age. Its label and its reference are name.
func (w *fleetWorld) row(t *testing.T, name, status string, age time.Duration) int64 {
	t.Helper()
	ref := "ns/" + name
	if status == "pending" {
		ref = ""
	}
	return w.scalar(t, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, metadata, requested_at, released_at)
		VALUES ($1, $2, $3, 'fake', $4, $5::allocation_status, jsonb_build_object('ggscale.dev/resolution-id', $6::text),
		        now() - make_interval(secs => $7), CASE WHEN $5 = 'shutdown' THEN now() - make_interval(secs => $7) END) RETURNING id`,
		w.tenant, w.project, w.fleet, ref, status, name, age.Seconds())
}

func (w *fleetWorld) match(t *testing.T, id string, allocation int64, age time.Duration, claimed bool) {
	t.Helper()
	_, err := w.raw.Exec(t.Context(), `INSERT INTO matchmaker_matches (id, tenant_id, project_id, mode, fleet_id, roster, created_at, expires_at, allocation_id, claimed_at)
		VALUES ($1, $2, $3, 'fleet_allocation', $4, '[]', now() - make_interval(secs => $5), now() + interval '20 hours', $6, CASE WHEN $7 THEN now() END)`,
		id, w.tenant, w.project, w.fleet, age.Seconds(), allocation, claimed)
	require.NoError(t, err)
}

func (w *fleetWorld) status(t *testing.T, id int64) string {
	t.Helper()
	var s string
	require.NoError(t, w.raw.QueryRow(t.Context(), `SELECT status::text FROM game_server_allocations WHERE id = $1`, id).Scan(&s))
	return s
}

func (w *fleetWorld) sweep(t *testing.T) error {
	t.Helper()
	return jobs.SweepFleetWith(t.Context(), w.pool, w.manager, 5*time.Minute, withLimits(jobs.FleetConnectionOptions{}))
}

func (w *fleetWorld) running() []string { return slices.Sorted(maps.Keys(w.cluster.servers)) }

func TestSweepFleetWith_rows(t *testing.T) {
	const hour = time.Hour
	for name, tc := range map[string]struct {
		status  string
		age     time.Duration
		running bool
		hidden  bool
		listErr error
		want    string
	}{
		"should end the row of a server that is gone":                {"ready", hour, false, false, nil, "shutdown"},
		"should keep the row of a server that runs":                  {"ready", hour, true, false, nil, "ready"},
		"should keep the row of a server that the list missed":       {"ready", hour, true, true, nil, "ready"},
		"should change nothing when the cluster gives no list":       {"ready", hour, false, false, errors.New("down"), "ready"},
		"should end a start whose server process stopped":            {"pending", hour, false, false, nil, "shutdown"},
		"should keep a start that can still run":                     {"pending", time.Minute, false, false, nil, "pending"},
		"should try a failed stop again, so that no server stays on": {"failed", hour, true, false, nil, "shutdown"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFleetWorld(t)
			id := w.row(t, "gs", tc.status, tc.age)
			if tc.running {
				w.cluster.servers["ns/gs"] = "gs"
			}
			if tc.hidden {
				w.cluster.hidden = "ns/gs"
			}
			w.cluster.listErr = tc.listErr

			err := w.sweep(t)

			assert.Equal(t, []any{tc.want, tc.listErr != nil}, []any{w.status(t, id), err != nil})
			assert.Equal(t, tc.running && tc.want != "shutdown", len(w.running()) == 1)
		})
	}
}

// Two installations can share a cluster. A label that this database does not
// know belongs to the other one.
func TestSweepFleetWith_should_stop_only_a_server_whose_row_has_ended(t *testing.T) {
	w := newFleetWorld(t)
	w.row(t, "ended", "shutdown", time.Hour)
	w.row(t, "live", "ready", time.Hour)
	w.cluster.servers = map[string]string{"ns/ended": "ended", "ns/live": "live", "ns/other": "label-of-another-installation"}

	require.NoError(t, w.sweep(t))

	assert.Equal(t, []string{"ns/live", "ns/other"}, w.running())
}

func TestSweepFleetWith_should_stop_a_match_server_that_no_player_asked_for(t *testing.T) {
	for name, tc := range map[string]struct {
		age     time.Duration
		claimed bool
		want    string
	}{
		"after 5 minutes":           {6 * time.Minute, false, "shutdown"},
		"not before 5 minutes":      {4 * time.Minute, false, "ready"},
		"not when a player claimed": {6 * time.Minute, true, "ready"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFleetWorld(t)
			id := w.row(t, "gs", "ready", tc.age)
			w.match(t, "mm_1", id, tc.age, tc.claimed)
			w.cluster.servers["ns/gs"] = "gs"

			require.NoError(t, w.sweep(t))

			assert.Equal(t, tc.want, w.status(t, id))
		})
	}
}

// The hourly limit of server starts for each player counts these rows.
func TestSweepFleetWith_should_keep_the_match_row_for_an_hour(t *testing.T) {
	w := newFleetWorld(t)
	w.match(t, "mm_new", w.row(t, "a", "ready", time.Hour), 10*time.Minute, false)
	w.match(t, "mm_old", w.row(t, "b", "ready", time.Hour), 2*time.Hour, false)

	require.NoError(t, w.sweep(t))

	assert.Equal(t, []int64{1, 1}, []int64{
		w.scalar(t, `SELECT count(*) FROM matchmaker_matches`),
		w.scalar(t, `SELECT count(*) FROM matchmaker_matches WHERE id = 'mm_new'`),
	})
}

func TestSweepFleetWith_should_try_a_failed_stop_again_on_the_next_run(t *testing.T) {
	w := newFleetWorld(t)
	w.row(t, "ended", "shutdown", time.Hour)
	w.cluster.servers["ns/ended"] = "ended"
	w.cluster.stopErr = errors.New("cluster down")
	require.Error(t, w.sweep(t))
	w.cluster.stopErr = nil

	require.NoError(t, w.sweep(t))

	assert.Empty(t, w.running())
}

func TestMatchmakerGC_should_delete_old_ended_allocations(t *testing.T) {
	w := newFleetWorld(t)
	old := w.row(t, "old", "shutdown", 48*time.Hour)
	recent := w.row(t, "recent", "shutdown", time.Hour)
	live := w.row(t, "live", "ready", 48*time.Hour)

	require.NoError(t, jobs.NewMatchmakerGCWorker(w.pool, w.manager, 24*time.Hour).Work(t.Context(), nil))

	assert.Equal(t, int64(2), w.scalar(t, `SELECT count(*) FROM game_server_allocations WHERE id = ANY($1)`, []int64{old, recent, live}))
	assert.Zero(t, w.scalar(t, `SELECT count(*) FROM game_server_allocations WHERE id = $1`, old))
}

// pluginLike is a plugin that exits during a start, or whose server appears late.
type pluginLike struct {
	*fakeCluster
	down    bool // the plugin process is gone
	late    bool // the server of the lost start appears after the cleanup
	started bool
}

func (p *pluginLike) Allocate(_ context.Context, _ *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	if !p.late {
		p.servers["ns/lost"] = req.Labels[fleet.ResolutionLabel]
		p.down = true
	}
	p.started = true
	return nil, errors.New("plugin exited")
}

func (p *pluginLike) CleanupResolution(ctx context.Context, conn *fleet.Connection, project int64, id string, cfg map[string]string) error {
	if p.down {
		return errors.New("fleet plugin: supervisor has no live plugin")
	}
	err := p.fakeCluster.CleanupResolution(ctx, conn, project, id, cfg)
	if p.late && p.started {
		p.started = false
		p.servers["ns/lost"] = id
	}
	return err
}

func TestSweepFleetWith_should_stop_the_server_of_a_lost_start(t *testing.T) {
	for name, late := range map[string]bool{"plugin exits during the start": false, "server appears after the cleanup": true} {
		t.Run(name, func(t *testing.T) {
			w := newFleetWorld(t)
			b := &pluginLike{fakeCluster: w.cluster, late: late}
			w.manager = fleet.NewManager(fleet.NewPostgresStore(w.pool), fleet.NewPostgresFleetStore(w.pool, nil), b, fleet.ManagerOptions{MaxLiveAllocations: 1, Grants: testgrants.Allow{}})
			_, err := w.manager.Allocate(db.WithTenant(t.Context(), w.tenant), fleet.AllocationRequest{TenantID: w.tenant, ProjectID: w.project, FleetID: w.fleet, Region: "eu"})
			require.Error(t, err)
			counted := w.scalar(t, `SELECT count(*) FROM game_server_allocations WHERE released_at IS NULL`)
			require.Equal(t, !late, counted == 1, "a server that can still run counts for the limit")
			b.down = false // the supervisor started the plugin again
			_, err = w.raw.Exec(t.Context(), `UPDATE game_server_allocations SET requested_at = now() - interval '2 hours', released_at = released_at - interval '2 hours'`)
			require.NoError(t, err)

			for range 3 {
				require.NoError(t, w.sweep(t))
			}

			assert.Empty(t, w.running())
			assert.Zero(t, w.scalar(t, `SELECT count(*) FROM game_server_allocations WHERE released_at IS NULL`), "rows that count for the limit")
		})
	}
}

// The live limit counts every unreleased row of the project, also a row of a
// backend name that this server does not run, until an operator releases it.
func TestAllocate_should_count_the_unreleased_servers_of_another_backend(t *testing.T) {
	w := newFleetWorld(t)
	w.row(t, "old", "ready", time.Hour)
	_, err := w.raw.Exec(t.Context(), `UPDATE game_server_allocations SET backend = 'plugin:other'`)
	require.NoError(t, err)
	m := fleet.NewManager(fleet.NewPostgresStore(w.pool), fleet.NewPostgresFleetStore(w.pool, nil), w.cluster, fleet.ManagerOptions{MaxLiveAllocations: 1, Grants: testgrants.Allow{}})
	require.NoError(t, jobs.SweepFleetWith(t.Context(), w.pool, m, 5*time.Minute, withLimits(jobs.FleetConnectionOptions{}))) // the sweep does not end a row of another backend

	_, err = m.Allocate(db.WithTenant(t.Context(), w.tenant), fleet.AllocationRequest{TenantID: w.tenant, ProjectID: w.project, FleetID: w.fleet, Region: "eu"})

	assert.ErrorIs(t, err, fleet.ErrLiveAllocationLimit)
}

func TestClaimMatch_should_refuse_a_match_that_ended_after_the_transaction_began(t *testing.T) {
	w := newFleetWorld(t)
	id := w.row(t, "gs", "ready", 6*time.Minute)
	w.match(t, "mm_1", id, 6*time.Minute, false)
	maps.Copy(w.cluster.servers, map[string]string{"ns/gs": "gs"})

	err := w.pool.Q(db.WithTenant(t.Context(), w.tenant), func(tx pgx.Tx) error {
		require.NoError(t, w.sweep(t)) // the job runs between BEGIN and the UPDATE of the poll
		_, err := sqlcgen.New(tx).ClaimMatchmakerMatch(t.Context(), "mm_1")
		return err
	})

	assert.ErrorIs(t, err, pgx.ErrNoRows, "the poll got the address of a server that is stopped")
}
