//go:build integration

package db_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/cacheinvalidation"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/projectadmin"
)

type invalidationEvent struct {
	Kind     string `json:"kind"`
	TenantID int64  `json:"tenant_id"`
	PlayerID int64  `json:"player_id"`
}

// listenInvalidations subscribes to the cache-invalidation channel and returns
// the decoded events. It returns once LISTEN is ready.
func listenInvalidations(t *testing.T, pool *pgxpool.Pool) <-chan invalidationEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	events := make(chan invalidationEvent, 8)
	listenDone := make(chan error, 1)
	go func() {
		listenDone <- db.NewPool(pool).ListenChannelReady(ctx, cacheinvalidation.Channel, func() { close(ready) }, func(payload string) {
			var e invalidationEvent
			if json.Unmarshal([]byte(payload), &e) == nil {
				events <- e
			}
		})
	}()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-listenDone)
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("cache invalidation listener did not become ready")
	}
	return events
}

func nextInvalidation(t *testing.T, events <-chan invalidationEvent) invalidationEvent {
	t.Helper()
	select {
	case e := <-events:
		return e
	case <-time.After(time.Second):
		t.Fatal("no cache invalidation within one second")
		return invalidationEvent{}
	}
}

// commitNotify sends one committed override notification. Tests send it after
// the write under test: if that write sent nothing, this is the first event.
func commitNotify(t *testing.T, pool *pgxpool.Pool, tenantID int64) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, cacheinvalidation.NotifyOverrides(ctx, tx, tenantID))
	require.NoError(t, tx.Commit(ctx))
}

func TestCacheInvalidation_should_deliver_notifications_sent_in_a_committed_write(t *testing.T) {
	pool := startMigrated(t)
	events := listenInvalidations(t, pool)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, cacheinvalidation.NotifyAPIKeys(ctx, tx, 7))
	require.NoError(t, cacheinvalidation.NotifySessionEpochs(ctx, tx, 8, 9))

	require.NoError(t, tx.Commit(ctx))

	got := []invalidationEvent{nextInvalidation(t, events), nextInvalidation(t, events), nextInvalidation(t, events)}
	assert.Equal(t, []invalidationEvent{
		{Kind: "api_key", TenantID: 7},
		{Kind: "session_epoch", PlayerID: 8},
		{Kind: "session_epoch", PlayerID: 9},
	}, got)
}

func TestCacheInvalidation_should_not_deliver_notifications_of_a_rolled_back_write(t *testing.T) {
	pool := startMigrated(t)
	events := listenInvalidations(t, pool)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, cacheinvalidation.NotifyAPIKeys(ctx, tx, 7))

	require.NoError(t, tx.Rollback(ctx))
	commitNotify(t, pool, 99)

	assert.Equal(t, invalidationEvent{Kind: "override", TenantID: 99}, nextInvalidation(t, events))
}

func TestCacheInvalidation_should_not_notify_on_tenant_player_count_change(t *testing.T) {
	pool := startMigrated(t)
	ctx := context.Background()
	var tenantID int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('cache-player-count') RETURNING id`).Scan(&tenantID))
	events := listenInvalidations(t, pool)

	_, err := pool.Exec(ctx, `UPDATE tenants SET player_count = player_count + 1 WHERE id = $1`, tenantID)
	require.NoError(t, err)
	commitNotify(t, pool, 99)

	assert.Equal(t, invalidationEvent{Kind: "override", TenantID: 99}, nextInvalidation(t, events))
}

func seedCacheProject(t *testing.T, pool *pgxpool.Pool) (tenantID, projectID, playerID int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('cache-go-path') RETURNING id`).Scan(&tenantID))
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO projects (tenant_id, name) VALUES ($1, 'cache-go-path') RETURNING id`, tenantID).Scan(&projectID))
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id) VALUES ($1, $2, 'cache-go-path') RETURNING id`,
		tenantID, projectID).Scan(&playerID))
	return tenantID, projectID, playerID
}

func TestCacheInvalidation_should_notify_override_when_invite_limits_change(t *testing.T) {
	pool := startMigrated(t)
	tenantID, projectID, _ := seedCacheProject(t, pool)
	events := listenInvalidations(t, pool)

	err := projectadmin.SetInviteLimits(context.Background(), db.NewPool(pool), nil, tenantID, projectID, 1, 1, projectadmin.Actor{})

	require.NoError(t, err)
	assert.Equal(t, invalidationEvent{Kind: "override", TenantID: tenantID}, nextInvalidation(t, events))
}

func TestCacheInvalidation_should_notify_session_epoch_when_a_player_is_disabled(t *testing.T) {
	pool := startMigrated(t)
	tenantID, projectID, playerID := seedCacheProject(t, pool)
	events := listenInvalidations(t, pool)

	err := projectadmin.SetPlayerDisabled(context.Background(), db.NewPool(pool), tenantID, projectID, playerID, true, time.Now(), projectadmin.Actor{})

	require.NoError(t, err)
	assert.Equal(t, invalidationEvent{Kind: "session_epoch", PlayerID: playerID}, nextInvalidation(t, events))
}
