//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/projectadmin"
)

// insertGate is an advisory lock that the pause triggers of these tests
// take. The test holds it, so a request stops at a known statement.
const insertGate = 7100

// holdInserts stops each insert into table that matches when until the
// returned function runs.
func holdInserts(t *testing.T, c *cluster, table, when string) (release func()) {
	t.Helper()
	ctx := context.Background()
	_, err := c.bootstrapPool.Exec(ctx, fmt.Sprintf(`
CREATE FUNCTION insert_gate() RETURNS trigger AS $$
BEGIN
	PERFORM pg_advisory_xact_lock_shared(%d);
	RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER insert_gate BEFORE INSERT ON %s
FOR EACH ROW WHEN (%s) EXECUTE FUNCTION insert_gate()`, insertGate, table, when))
	require.NoError(t, err)
	tx, err := c.bootstrapPool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, insertGate)
	require.NoError(t, err)
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(ctx) }) }
	t.Cleanup(release)
	return release
}

// waitForLockWaiters returns when n sessions of this database wait for
// a lock in a statement that contains fragment.
func waitForLockWaiters(t *testing.T, c *cluster, fragment string, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return lockWaiters(c, fragment) >= n }, 15*time.Second, 10*time.Millisecond, "waiters for %q", fragment)
}

// lockWaiters counts the sessions that wait for a lock in a statement that
// contains fragment.
func lockWaiters(c *cluster, fragment string) int {
	var got int
	err := c.bootstrapPool.QueryRow(context.Background(), `
SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database() AND wait_event_type = 'Lock'
  AND query ILIKE '%' || $1 || '%' AND pid <> pg_backend_pid()`, fragment).Scan(&got)
	if err != nil {
		return 0
	}
	return got
}

// setMaxConns gives the cluster an app pool with n connections.
func setMaxConns(t *testing.T, c *cluster, n int32) {
	t.Helper()
	cfg := c.appPool.Config().Copy()
	cfg.MaxConns = n
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	c.appPool = pool
}

// The purge holds the row of its tenant. The requests that wait for this row
// must leave connections for the other tenants.
func TestTenantLock_waiting_requests_of_one_tenant_should_not_stop_another_tenant(t *testing.T) {
	const conns = 10
	for name, request := range map[string]func(base string, player int64, n int) (method, target string){
		"saves": func(base string, player int64, n int) (string, string) {
			return http.MethodPut, serverStorageURL(base, player, fmt.Sprint("k", n))
		},
		"sign-ups": func(base string, _ int64, _ int) (string, string) {
			return http.MethodPost, base + "/v1/auth/anonymous"
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "busy")
			tenantB, projectB := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "other")
			busy := insertPlayer(t, c, tenantA, projectA, "busy")
			reader := insertPlayer(t, c, tenantB, projectB, "reader")
			setMaxConns(t, c, conns)
			srv := newQuotaServerWithAllowAllLimiter(t, c)
			purge, err := c.bootstrapPool.Begin(context.Background())
			require.NoError(t, err)
			defer func() { _ = purge.Rollback(context.Background()) }()
			_, err = purge.Exec(context.Background(), `SELECT 1 FROM tenants WHERE id = $1 FOR NO KEY UPDATE`, tenantA)
			require.NoError(t, err)
			var wg sync.WaitGroup
			for i := range 2 * conns {
				wg.Go(func() {
					method, target := request(srv.URL, busy, i)
					storageRequestStatus(method, target, "busy", "", []byte(`1`), "")
				})
			}
			waitForLockWaiters(t, c, "tenants", 8)

			done := make(chan int, 1)
			go func() {
				done <- storageRequestStatus(http.MethodGet, serverStorageURL(srv.URL, reader, ""), "other", "", nil, "").status
			}()
			status := 0
			select {
			case status = <-done:
			case <-time.After(3 * time.Second):
			}
			require.NoError(t, purge.Rollback(context.Background()))
			wg.Wait()

			assert.Equal(t, http.StatusOK, status)
		})
	}
}

// A sign-in of a player that exists does not lock the row of the tenant, so
// it must not wait for the requests that do.
func TestTenantLock_waiting_saves_should_not_stop_the_sign_in_of_a_player_that_exists(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "busy")
	priv := seedCustomTokenKey(t, c, tenantID)
	saver := insertPlayer(t, c, tenantID, projectID, "saver")
	setMaxConns(t, c, 10)
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	signIn := func() int {
		body, err := json.Marshal(map[string]string{"token": signCustomToken(t, priv, "returning")})
		require.NoError(t, err)
		return storageRequestStatus(http.MethodPost, srv.URL+"/v1/auth/custom-token", "busy", "", body, "").status
	}
	require.Equal(t, http.StatusOK, signIn())
	purge, err := c.bootstrapPool.Begin(context.Background())
	require.NoError(t, err)
	defer func() { _ = purge.Rollback(context.Background()) }()
	_, err = purge.Exec(context.Background(), `SELECT 1 FROM tenants WHERE id = $1 FOR NO KEY UPDATE`, tenantID)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			storageRequestStatus(http.MethodPut, serverStorageURL(srv.URL, saver, fmt.Sprint("k", i)), "busy", "", []byte(`1`), "")
		})
	}
	waitForLockWaiters(t, c, "tenants", 8)

	done := make(chan int, 1)
	go func() { done <- signIn() }()
	status := 0
	select {
	case status = <-done:
	case <-time.After(3 * time.Second):
	}
	require.NoError(t, purge.Rollback(context.Background()))
	wg.Wait()

	assert.Equal(t, http.StatusOK, status)
}

func TestStorage_a_first_save_and_a_leaderboard_create_at_the_same_time_should_both_succeed(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "save-abba")
	playerID := insertPlayer(t, c, tenantID, projectID, "saver")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	release := holdInserts(t, c, "leaderboards", "true")

	var wg sync.WaitGroup
	var createErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, createErr = projectadmin.CreateLeaderboard(context.Background(), db.NewPool(c.appPool), tenantID, projectID,
			projectadmin.LeaderboardSettings{Name: "scores", SortOrder: "desc", ScoreOperator: "best", ResetSchedule: "none"}, projectadmin.Actor{})
	}()
	waitForLockWaiters(t, c, "INTO leaderboards", 1)
	var saved storageHTTPResult
	wg.Add(1)
	go func() {
		defer wg.Done()
		saved = storageRequestStatus(http.MethodPut, serverStorageURL(srv.URL, playerID, "first"), "save-abba", "", []byte(`{"v":1}`), "")
	}()
	waitForLockWaiters(t, c, "INTO storage_objects", 1)
	release()
	wg.Wait()

	assert.NoError(t, createErr)
	assert.Equal(t, http.StatusOK, saved.status, saved.body)
}

// Each insert with a foreign key to the tenant holds this lock until its commit.
func TestStorage_a_save_should_not_wait_for_an_open_insert_of_the_tenant(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "save-share")
	playerID := insertPlayer(t, c, tenantID, projectID, "saver")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	insert, err := c.bootstrapPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = insert.Rollback(ctx) }()
	_, err = insert.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR KEY SHARE`, tenantID)
	require.NoError(t, err)

	saved := make(chan storageHTTPResult, 1)
	go func() {
		saved <- storageRequestStatus(http.MethodPut, serverStorageURL(srv.URL, playerID, "save"), "save-share", "", []byte(`{"v":1}`), "")
	}()

	select {
	case got := <-saved:
		assert.Equal(t, http.StatusOK, got.status, got.body)
	case <-time.After(5 * time.Second):
		assert.Fail(t, "the save waits for the open insert")
		_ = insert.Rollback(ctx)
		<-saved
	}
}

func TestStorage_delete_should_remove_the_stored_value(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "save-remove")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access := anonymousLogin(t, srv.URL, "save-remove")
	target := srv.URL + "/v1/storage/objects/save"
	require.Equal(t, http.StatusOK, storageRequestStatus(http.MethodPut, target, "save-remove", access, []byte(`{"v":1}`), "").status)

	del := storageRequestStatus(http.MethodDelete, target, "save-remove", access, nil, "")

	require.Equal(t, http.StatusNoContent, del.status, del.body)
	var rows int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM storage_objects WHERE tenant_id = $1`, tenantID).Scan(&rows))
	assert.Zero(t, rows, "a deleted save must not stay in the table")
}

// The order needs a grace period that is shorter than the time a request can
// be open. The default is 30 days, so this is a latent defect.
func TestStorage_a_purge_and_an_open_save_delete_should_free_the_bytes_once(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "save-purge")
	other := insertPlayer(t, c, tenantID, projectID, "save-purge-other")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access, playerID := anonymousLoginWithID(t, srv.URL, "save-purge")
	require.Equal(t, http.StatusOK, storageRequestStatus(http.MethodPut, srv.URL+"/v1/storage/objects/save", "save-purge", access, []byte(`{"blob":"0123456789"}`), "").status)
	require.Equal(t, http.StatusOK, storageRequestStatus(http.MethodPut, serverStorageURL(srv.URL, other, "keep"), "save-purge", "", []byte(`{"blob":"0123456789abcdef"}`), "").status)
	_, err := c.bootstrapPool.Exec(ctx, `INSERT INTO presence (tenant_id, player_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, tenantID, playerID)
	require.NoError(t, err)

	// The delete request passes its session check and stops at the object lock.
	objectLock, err := c.bootstrapPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = objectLock.Rollback(ctx) }()
	_, err = objectLock.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, fmt.Sprintf("%d:%d:%d:save", tenantID, projectID, playerID))
	require.NoError(t, err)
	deleted := make(chan storageHTTPResult, 1)
	go func() {
		deleted <- storageRequestStatus(http.MethodDelete, srv.URL+"/v1/storage/objects/save", "save-purge", access, nil, "")
	}()
	waitForLockWaiters(t, c, "pg_advisory_xact_lock", 1)

	// The purge reads the live bytes and stops in the cascade of the delete.
	_, err = c.bootstrapPool.Exec(ctx, `UPDATE project_players SET disabled_at = now(), delete_requested_at = now() WHERE id = $1`, playerID)
	require.NoError(t, err)
	presence, err := c.bootstrapPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = presence.Rollback(ctx) }()
	_, err = presence.Exec(ctx, `SELECT 1 FROM presence WHERE player_id = $1 FOR UPDATE`, playerID)
	require.NoError(t, err)
	purged := make(chan error, 1)
	go func() {
		purged <- jobs.SweepDuePlayerDeletes(ctx, db.NewPool(c.appPool), time.Millisecond, time.Now().Add(time.Second))
	}()
	waitForLockWaiters(t, c, "DELETE FROM", 1)

	// The delete ends now, or it waits for the purge.
	require.NoError(t, objectLock.Rollback(ctx))
	require.Eventually(t, func() bool {
		return len(deleted) == 1 || lockWaiters(c, "FROM tenants") > 0
	}, 15*time.Second, 10*time.Millisecond)
	require.NoError(t, presence.Rollback(ctx))
	require.NoError(t, <-purged)
	got := <-deleted
	require.Equal(t, http.StatusNoContent, got.status, got.body)

	var counted, live int64
	require.NoError(t, c.bootstrapPool.QueryRow(ctx, `
SELECT (SELECT total_bytes FROM tenant_storage_usage WHERE tenant_id = $1),
       (SELECT sum(octet_length(value::text) + octet_length(key)) FROM storage_objects WHERE tenant_id = $1 AND deleted_at IS NULL)`, tenantID).Scan(&counted, &live))
	t.Logf("counter %d, live bytes %d", counted, live)
	assert.Equal(t, live, counted)
}
