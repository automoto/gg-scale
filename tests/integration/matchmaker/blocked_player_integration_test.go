//go:build integration

// e2e:bucket b

package matchmaker_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/matchmaker"
)

const banPlayerSQL = `WITH acc AS (
	INSERT INTO player_accounts (email, password_hash) VALUES ('blocked@example.test', 'x'::bytea) RETURNING id),
 linked AS (UPDATE project_players SET player_account_id = (SELECT id FROM acc) WHERE id = $1 RETURNING tenant_id)
 INSERT INTO tenant_player_bans (tenant_id, player_account_id) SELECT linked.tenant_id, acc.id FROM linked, acc`

const disablePlayerSQL = `UPDATE project_players SET disabled_at = now() WHERE id = $1`

type blockedWorld struct {
	queue               *matchmaker.PGQueue
	tenantID, projectID int64
	blocked, good       int64
	status              func(player int64) string
	exec                func(sql string, args ...any)
}

func newBlockedWorld(t *testing.T) blockedWorld {
	t.Helper()
	pool := startMigratedDB(t)
	tenantID, projectID, blocked := seedTenantProjectPlayer(t, pool, "blocked", "blocked")
	_, _, good := seedTenantProjectPlayerInto(t, pool, tenantID, projectID, "good")
	return blockedWorld{
		queue: matchmaker.NewPGQueue(db.NewPool(pool)), tenantID: tenantID, projectID: projectID, blocked: blocked, good: good,
		status: func(player int64) string {
			var s string
			require.NoError(t, pool.QueryRow(context.Background(),
				`SELECT status::text FROM matchmaking_tickets WHERE player_id = $1`, player).Scan(&s))
			return s
		},
		exec: func(sql string, args ...any) {
			_, err := pool.Exec(context.Background(), sql, args...)
			require.NoError(t, err)
		},
	}
}

func (w blockedWorld) enqueue(t *testing.T, req matchmaker.EnqueueRequest) {
	t.Helper()
	req.TenantID, req.ProjectID = w.tenantID, w.projectID
	_, err := w.queue.Enqueue(db.WithTenant(context.Background(), w.tenantID), req)
	require.NoError(t, err)
}

func TestWorker_should_cancel_the_ticket_of_a_blocked_player(t *testing.T) {
	for name, block := range map[string]string{"tenant ban": banPlayerSQL, "project disable": disablePlayerSQL} {
		t.Run(name, func(t *testing.T) {
			w := newBlockedWorld(t)
			for _, player := range []int64{w.blocked, w.good} {
				w.enqueue(t, matchmaker.EnqueueRequest{PlayerID: player, Mode: matchmaker.ModeMatchOnly, GameMode: "g", MinCount: 2, MaxCount: 2})
			}
			w.exec(block, w.blocked)

			err := matchmaker.NewWorker(w.queue, nil, nil, matchmaker.WorkerConfig{}).Tick(context.Background())

			require.NoError(t, err)
			assert.Equal(t, []string{"cancelled", "queued"}, []string{w.status(w.blocked), w.status(w.good)})
		})
	}
}

func TestWorker_should_not_match_a_player_who_is_blocked_while_the_server_starts(t *testing.T) {
	w := newBlockedWorld(t)
	w.exec(`INSERT INTO fleets (id, tenant_id, project_id, name, backend, config) VALUES (1, $1, $2, 'f', 'fake', '{}')`, w.tenantID, w.projectID)
	w.exec(`INSERT INTO game_server_allocations (id, tenant_id, project_id, fleet_id, backend, status) VALUES (1, $1, $2, 1, 'fake', 'ready')`, w.tenantID, w.projectID)
	for _, player := range []int64{w.blocked, w.good} {
		w.enqueue(t, matchmaker.EnqueueRequest{PlayerID: player, FleetID: 1, Region: "eu", Mode: matchmaker.ModeFleetAllocation, GameMode: "g", MinCount: 2, MaxCount: 2})
	}
	alloc := &banningAllocator{ban: func() { w.exec(disablePlayerSQL, w.blocked) }}

	err := matchmaker.NewWorker(w.queue, alloc, nil, matchmaker.WorkerConfig{ClaimTTL: time.Minute}).Tick(context.Background())

	require.NoError(t, err)
	assert.Equal(t, "queued", w.status(w.good))
	assert.Equal(t, 1, alloc.stopped)
}

type banningAllocator struct {
	ban     func()
	stopped int
}

func (a *banningAllocator) Allocate(context.Context, fleet.AllocationRequest) (*fleet.Allocation, error) {
	a.ban()
	return &fleet.Allocation{ID: 1, BackendRef: "r", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
}

func (a *banningAllocator) Deallocate(context.Context, fleet.AllocationID) error {
	a.stopped++
	return nil
}
