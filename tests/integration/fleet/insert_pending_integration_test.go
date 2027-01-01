//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/rbac"
)

// pendingSetup is a project with a connection, a fleet on it and the
// fleet_connections and dedicated_servers grants. The authorizer keeps
// grants in its cache for an hour, so a test sees what an uncached read
// changes.
type pendingSetup struct {
	connectionsDB
	authz *rbac.Authorizer
	store *fleet.PostgresStore
	conn  *fleet.Connection
	fleet int64
}

func startPendingSetup(t *testing.T) pendingSetup {
	t.Helper()
	d := startConnectionsDB(t)
	authz, err := rbac.NewAuthorizerWithOptions(d.app, rbac.Options{FeatureGrantCacheTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(authz.Close)
	s := pendingSetup{connectionsDB: d, authz: authz}
	s.store = fleet.NewPostgresStore(d.app)
	s.store.Grants = authz
	s.conn = createConnection(t, d.store(t), d.tenantA, d.a1, "own")
	s.fleet = insertConnectionFleet(t, d, d.tenantA, d.a1, s.conn.ID)
	d.asOwner(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, 'fleet_connections', true, 'set by the test'), ($1, 'dedicated_servers', true, 'set by the test')`, d.tenantA)
	return s
}

// insertConnectionFleet stores a fleet on a connection as the migration role:
// the fleet writes with a connection are not part of this test.
func insertConnectionFleet(t *testing.T, d connectionsDB, tenantID, projectID, connectionID int64) int64 {
	t.Helper()
	var id int64
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, $3, 'plugin:agones', $4) RETURNING id`,
		tenantID, projectID, fmt.Sprintf("conn-fleet-%d", connectionID), connectionID).Scan(&id))
	return id
}

func (s pendingSetup) ctx() context.Context { return db.WithTenant(context.Background(), s.tenantA) }

func (s pendingSetup) request(maxLive int) fleet.AllocationRequest {
	return fleet.AllocationRequest{TenantID: s.tenantA, ProjectID: s.a1, FleetID: s.fleet, MaxLive: maxLive}
}

func (s pendingSetup) ref() *fleet.ConnectionRef {
	return &fleet.ConnectionRef{ID: s.conn.ID, LockedVersion: s.conn.LockedVersion}
}

func (s pendingSetup) countRows(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, s.owner.QueryRow(context.Background(), `SELECT count(*) FROM game_server_allocations WHERE project_id = $1`, s.a1).Scan(&n))
	return n
}

func TestInsertPending_should_record_the_connection_that_it_read_again(t *testing.T) {
	// Arrange
	s := startPendingSetup(t)

	// Act
	id, conn, err := s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", s.ref())

	// Assert
	require.NoError(t, err)
	var stored int64
	require.NoError(t, s.owner.QueryRow(context.Background(), `SELECT connection_id FROM game_server_allocations WHERE id = $1`, int64(id)).Scan(&stored))
	assert.Equal(t, []int64{s.conn.ID, s.conn.ID}, []int64{stored, conn.ID})
}

func TestInsertPending_without_a_connection_should_store_no_connection(t *testing.T) {
	s := startPendingSetup(t)

	id, conn, err := s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", nil)

	require.NoError(t, err)
	var stored *int64
	require.NoError(t, s.owner.QueryRow(context.Background(), `SELECT connection_id FROM game_server_allocations WHERE id = $1`, int64(id)).Scan(&stored))
	assert.Equal(t, []any{(*int64)(nil), (*fleet.Connection)(nil)}, []any{stored, conn})
}

// The connection was read before the insert; a delete committed between
// that read and the insert must stop the insert.
func TestInsertPending_should_refuse_a_connection_deleted_after_it_was_read(t *testing.T) {
	s := startPendingSetup(t)
	s.asOwner(t, `UPDATE fleet_connections SET deleted_at = now(), credentials = '{}', version = version + 1 WHERE id = $1`, s.conn.ID)

	_, _, err := s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", s.ref())

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionGone), s.countRows(t)})
}

// The address is a locked field: its change, as the connection write stores
// it (a new locked version), stops the start.
func TestInsertPending_should_refuse_when_the_address_changed_after_it_was_read(t *testing.T) {
	s := startPendingSetup(t)
	s.asOwner(t, `UPDATE fleet_connections SET settings = '{"api_url":"https://k8s-new.example.com"}', locked_version = locked_version + 1, version = version + 1 WHERE id = $1`, s.conn.ID)

	_, _, err := s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", s.ref())

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionChanged), s.countRows(t)})
}

// A change of a field that is not locked (the name) does not stop the start,
// and the start gets the values that the second read found.
func TestInsertPending_should_return_the_row_of_the_second_read(t *testing.T) {
	s := startPendingSetup(t)
	s.asOwner(t, `UPDATE fleet_connections SET name = 'renamed', version = version + 1 WHERE id = $1`, s.conn.ID)

	_, conn, err := s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", s.ref())

	require.NoError(t, err)
	assert.Equal(t, []any{s.conn.Version + 1, "renamed"}, []any{conn.Version, conn.Name})
}

// The cache of the authorizer still says granted after the removal. The
// insert reads the grant row and stops.
func TestInsertPending_should_refuse_after_the_grant_is_removed_with_a_warm_cache(t *testing.T) {
	// Arrange
	s := startPendingSetup(t)
	warm, err := s.authz.FeatureEnabled(context.Background(), s.tenantA, s.a1, rbac.FeatureFleetConnections)
	require.NoError(t, err)
	require.True(t, warm)
	s.asOwner(t, `UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'fleet_connections'`, s.tenantA)
	cached, err := s.authz.FeatureEnabled(context.Background(), s.tenantA, s.a1, rbac.FeatureFleetConnections)
	require.NoError(t, err)
	require.True(t, cached, "the cache must still say granted for this test to mean anything")

	// Act
	_, _, err = s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", s.ref())

	// Assert
	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrFeatureRevoked), s.countRows(t)})
}

func TestInsertPending_with_a_connection_and_no_grant_reader_should_refuse(t *testing.T) {
	s := startPendingSetup(t)
	s.store.Grants = nil

	_, _, err := s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", s.ref())

	assert.ErrorIs(t, err, fleet.ErrFeatureRevoked)
}

func TestInsertPending_should_refuse_a_connection_of_another_project(t *testing.T) {
	s := startPendingSetup(t)
	other := createConnection(t, s.connectionsDB.store(t), s.tenantA, s.a2, "other-project")

	_, _, err := s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", &fleet.ConnectionRef{ID: other.ID, LockedVersion: other.LockedVersion})

	assert.ErrorIs(t, err, fleet.ErrConnectionGone)
}

// The live limit counts every unreleased row of the project: of the platform
// default, of each connection, and of a backend that no longer runs.
func TestInsertPending_should_count_rows_of_every_backend_and_connection(t *testing.T) {
	s := startPendingSetup(t)
	_, _, err := s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", s.ref())
	require.NoError(t, err)
	_, _, err = s.store.InsertPending(s.ctx(), s.request(0), "plugin:agones", nil)
	require.NoError(t, err)
	_, _, err = s.store.InsertPending(s.ctx(), s.request(0), "plugin:old", nil)
	require.NoError(t, err)

	_, _, err = s.store.InsertPending(s.ctx(), s.request(3), "plugin:agones", nil)

	assert.ErrorIs(t, err, fleet.ErrLiveAllocationLimit)
}

// holdProjectLock takes the project lock in a transaction of the migration
// role and returns it open. fn runs in it after the lock, as a connection
// write of the owner would.
func (s pendingSetup) holdProjectLock(t *testing.T, fn func(tx pgx.Tx)) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := s.owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('fleet_live_alloc_cap', $1))`, s.a1)
	require.NoError(t, err)
	if fn != nil {
		fn(tx)
	}
	return tx
}

// waitForLockWait returns when one statement of the app role waits for an
// advisory lock. The limit is short: an insert that does not take the lock
// never waits.
func (s pendingSetup) waitForLockWait(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := s.owner.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&n)
		return err == nil && n == 1
	}, 10*time.Second, 10*time.Millisecond, "the insert did not wait for the project lock")
}

type insertResult struct {
	conn *fleet.Connection
	err  error
}

func (s pendingSetup) insertInBackground(maxLive int, ref *fleet.ConnectionRef) <-chan insertResult {
	out := make(chan insertResult, 1)
	go func() {
		_, conn, err := s.store.InsertPending(s.ctx(), s.request(maxLive), "plugin:agones", ref)
		out <- insertResult{conn: conn, err: err}
	}()
	return out
}

// The insert takes the project lock also with no live limit, so a connection
// write that holds the lock makes the insert wait.
func TestInsertPending_should_take_the_project_lock_with_no_live_limit(t *testing.T) {
	// Arrange
	s := startPendingSetup(t)
	holder := s.holdProjectLock(t, nil)

	// Act
	result := s.insertInBackground(0, nil)
	s.waitForLockWait(t)
	returnedEarly := len(result) == 1
	require.NoError(t, holder.Commit(context.Background()))
	got := <-result

	// Assert
	assert.Equal(t, []any{false, nil}, []any{returnedEarly, got.err})
}

// A delete of the connection holds the project lock and commits while the
// insert waits for it. The insert then reads the connection again and stops.
func TestInsertPending_should_see_a_delete_that_held_the_project_lock(t *testing.T) {
	// Arrange
	s := startPendingSetup(t)
	holder := s.holdProjectLock(t, func(tx pgx.Tx) {
		_, err := tx.Exec(context.Background(), `UPDATE fleet_connections SET deleted_at = now(), credentials = '{}', version = version + 1 WHERE id = $1`, s.conn.ID)
		require.NoError(t, err)
	})

	// Act
	result := s.insertInBackground(0, s.ref())
	s.waitForLockWait(t)
	require.NoError(t, holder.Commit(context.Background()))
	got := <-result

	// Assert
	assert.Equal(t, []any{true, 0}, []any{errors.Is(got.err, fleet.ErrConnectionGone), s.countRows(t)})
}

// Two starts at once with a limit of one: the lock orders them, so one waits
// and then sees the row of the other.
func TestInsertPending_should_keep_the_limit_with_two_starts_at_once(t *testing.T) {
	// Arrange
	s := startPendingSetup(t)
	holder := s.holdProjectLock(t, nil)
	first := s.insertInBackground(1, s.ref())
	s.waitForLockWait(t)
	second := s.insertInBackground(1, nil)
	require.Eventually(t, func() bool {
		var n int
		err := s.owner.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&n)
		return err == nil && n == 2
	}, 10*time.Second, 10*time.Millisecond)

	// Act
	require.NoError(t, holder.Commit(context.Background()))
	a, b := <-first, <-second

	// Assert
	limited := 0
	for _, err := range []error{a.err, b.err} {
		if errors.Is(err, fleet.ErrLiveAllocationLimit) {
			limited++
		}
	}
	assert.Equal(t, []int{1, 1}, []int{limited, s.countRows(t)})
}
