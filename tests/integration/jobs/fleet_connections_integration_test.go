//go:build integration

package jobs_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
)

// connCluster is a project plugin with the servers of each connection:
// connection id -> reference -> running. It records the connection of each
// call.
type connCluster struct {
	mu      sync.Mutex
	servers map[int64]map[string]bool
	calls   []string
	stopErr error
	listErr error
	// block makes each server list wait for the end of its context.
	block bool
	// refuse are the references whose stop answer does not name the
	// connection.
	refuse map[string]bool
	// statusErr is the answer of each state call, when set.
	statusErr error
	// hang are the connections whose calls wait for the end of their
	// context, as on a cluster that does not answer.
	hang map[int64]bool
	// labels makes the plugin search servers by label.
	labels bool
	// stopErrRef are the references whose stop fails.
	stopErrRef map[string]bool
	// testFail makes each connection test answer that the cluster is not
	// reachable.
	testFail bool
	// urlField adds an address field, api_url, to the field list.
	urlField bool
	// noFields makes the field list empty.
	noFields bool
}

// stops counts the stop calls on conn.
func (c *connCluster) stops(conn int64) int {
	n := 0
	for _, call := range c.called() {
		if call == fmt.Sprintf("stop:%d", conn) {
			n++
		}
	}
	return n
}

// hangs waits for the end of ctx when the calls of conn hang.
func (c *connCluster) hangs(ctx context.Context, conn *fleet.Connection) error {
	c.mu.Lock()
	hang := conn != nil && c.hang[conn.ID]
	c.mu.Unlock()
	if !hang {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (c *connCluster) record(call string, conn *fleet.Connection) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := int64(0)
	if conn != nil {
		id = conn.ID
	}
	c.calls = append(c.calls, fmt.Sprintf("%s:%d", call, id))
}

func (c *connCluster) called() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

func (c *connCluster) Name() string { return "plugin:fakeconn" }

func (c *connCluster) Allocate(context.Context, *fleet.Connection, fleet.AllocationRequest) (*fleet.Allocation, error) {
	return nil, fleet.ErrCapacity
}

func (c *connCluster) Deallocate(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, ref string) error {
	c.record("stop", conn)
	if err := c.hangs(ctx, conn); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopErr != nil {
		return c.stopErr
	}
	if c.stopErrRef[ref] {
		return fleet.ErrConnectionPermissions
	}
	if c.refuse[ref] {
		return fleet.ErrConnectionNotUsed
	}
	delete(c.servers[conn.ID], ref)
	return nil
}

func (c *connCluster) Status(ctx context.Context, conn *fleet.Connection, _ fleet.AllocationID, ref string) (fleet.Status, error) {
	c.record("status", conn)
	if err := c.hangs(ctx, conn); err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.statusErr != nil {
		return 0, c.statusErr
	}
	if c.servers[conn.ID][ref] {
		return fleet.StatusAllocated, nil
	}
	return fleet.StatusShutdown, nil
}

func (c *connCluster) Watch(context.Context, *fleet.Connection, fleet.AllocationID, string) (<-chan fleet.StatusUpdate, error) {
	return nil, fleet.ErrUnsupported
}

func (c *connCluster) HealthCheck(context.Context, *fleet.Connection) error { return nil }

func (c *connCluster) CleanupResolution(ctx context.Context, conn *fleet.Connection, _ int64, label string, _ map[string]string) error {
	if !c.labels {
		return fleet.ErrUnsupported
	}
	c.record("cleanup-"+label, conn)
	return c.hangs(ctx, conn)
}

func (c *connCluster) ListServers(ctx context.Context, conn *fleet.Connection) ([]fleet.RunningServer, error) {
	c.record("list", conn)
	if err := c.hangs(ctx, conn); err != nil {
		return nil, err
	}
	if c.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []fleet.RunningServer
	for ref := range c.servers[conn.ID] {
		out = append(out, fleet.RunningServer{BackendRef: ref, Status: fleet.StatusAllocated})
	}
	return out, c.listErr
}

func (c *connCluster) ConnectionFields() ([]fleet.ConnectionField, error) { return c.Fields(), nil }

func (c *connCluster) Fields() []fleet.ConnectionField {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.noFields {
		return nil
	}
	fields := []fleet.ConnectionField{{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true}}
	if c.urlField {
		fields = append(fields, fleet.ConnectionField{Key: "api_url", Label: "API URL", Type: fleet.FieldURL, Required: true})
	}
	return fields
}

func (c *connCluster) TestConnection(ctx context.Context, conn *fleet.Connection) (fleet.TestResult, error) {
	c.record("test", conn)
	if err := c.hangs(ctx, conn); err != nil {
		return fleet.TestResult{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.testFail {
		return fleet.TestResult{}, nil
	}
	return fleet.TestResult{Reachable: true, CredentialsOK: true}, nil
}

func (c *connCluster) ForgetConnection(context.Context, int64) error { return nil }

type connWorld struct {
	raw             *pgxpool.Pool
	pool            *db.Pool
	tenant, project int64
	cluster         *connCluster
	conns           *fleet.ConnectionStore
	authz           *rbac.Authorizer
	manager         *fleet.Manager
	admin           *fleet.ConnectionAdmin
}

func newConnWorld(t *testing.T) *connWorld {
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
	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	cipher, err := secretseal.NewDataCipher(key)
	require.NoError(t, err)
	w := &connWorld{raw: raw, pool: db.NewPool(app), cluster: &connCluster{servers: map[int64]map[string]bool{}}}
	w.conns, err = fleet.NewConnectionStore(w.pool, cipher)
	require.NoError(t, err)
	w.authz, err = rbac.NewAuthorizerWithOptions(w.pool, rbac.Options{FeatureGrantCacheTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(w.authz.Close)
	w.tenant = w.scalar(t, `INSERT INTO tenants (name) VALUES ('conn-cleanup') RETURNING id`)
	w.project = w.scalar(t, `INSERT INTO projects (tenant_id, name) VALUES ($1, 'game') RETURNING id`, w.tenant)
	w.exec(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, 'fleet_connections', true, 'set by the test')`, w.tenant)
	backends := map[string]fleet.Backend{"plugin:fakeconn": w.cluster}
	w.manager = fleet.NewManager(fleet.NewPostgresStore(w.pool), fleet.NewPostgresFleetStore(w.pool, nil), nil, fleet.ManagerOptions{
		ProjectBackends: backends, Connections: w.conns, Grants: w.authz,
	})
	w.admin = fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{Plugins: backends, Grants: w.authz})
	return w
}

func (w *connWorld) scalar(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, w.raw.QueryRow(t.Context(), sql, args...).Scan(&n))
	return n
}

func (w *connWorld) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := w.raw.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

func (w *connWorld) connection(t *testing.T, name string) int64 {
	t.Helper()
	return w.connectionOf(t, w.tenant, w.project, name)
}

func (w *connWorld) connectionOf(t *testing.T, tenant, project int64, name string) int64 {
	t.Helper()
	c, err := w.conns.Create(t.Context(), tenant, fleet.ConnectionCreate{
		ProjectID: project, Name: name, Plugin: "fakeconn", Secrets: fleet.Secrets{"token": "tok-JOBMARKER-" + name},
	})
	require.NoError(t, err)
	w.cluster.servers[c.ID] = map[string]bool{}
	return c.ID
}

// otherTenant adds a tenant with a project that has the fleet_connections
// grant.
func (w *connWorld) otherTenant(t *testing.T, name string) (int64, int64) {
	t.Helper()
	tenant := w.scalar(t, `INSERT INTO tenants (name) VALUES ($1) RETURNING id`, name)
	project := w.scalar(t, `INSERT INTO projects (tenant_id, name) VALUES ($1, 'game') RETURNING id`, tenant)
	w.exec(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, 'fleet_connections', true, 'set by the test')`, tenant)
	return tenant, project
}

// row adds a row on the connection. A row with a reference has a running
// server unless gone.
func (w *connWorld) row(t *testing.T, connID int64, status, ref string, gone bool) int64 {
	t.Helper()
	return w.rowOf(t, w.tenant, w.project, connID, status, ref, gone)
}

func (w *connWorld) rowOf(t *testing.T, tenant, project, connID int64, status, ref string, gone bool) int64 {
	t.Helper()
	fleetID := w.scalar(t, `INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id, deleted_at)
		VALUES ($1, $2, 'f-' || nextval('fleets_id_seq'), 'plugin:fakeconn', $3, now()) RETURNING id`, tenant, project, connID)
	id := w.scalar(t, `INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, connection_id, requested_at)
		VALUES ($1, $2, $3, 'plugin:fakeconn', $4, $5::allocation_status, $6, now() - interval '1 hour') RETURNING id`,
		tenant, project, fleetID, ref, status, connID)
	if ref != "" && !gone {
		w.cluster.servers[connID][ref] = true
	}
	return id
}

func (w *connWorld) health(t *testing.T, connID int64) string {
	t.Helper()
	var class *string
	require.NoError(t, w.raw.QueryRow(t.Context(), `SELECT health_class FROM fleet_connections WHERE id = $1`, connID).Scan(&class))
	return deref(class)
}

func (w *connWorld) released(t *testing.T, id int64) bool {
	t.Helper()
	var released bool
	require.NoError(t, w.raw.QueryRow(t.Context(), `SELECT released_at IS NOT NULL FROM game_server_allocations WHERE id = $1`, id).Scan(&released))
	return released
}

func (w *connWorld) revoke(t *testing.T) {
	t.Helper()
	w.exec(t, `UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'fleet_connections'`, w.tenant)
}

func (w *connWorld) sweep(t *testing.T, o jobs.FleetConnectionOptions) error {
	t.Helper()
	if o.Grants == nil {
		o.Grants = w.authz
	}
	return jobs.SweepFleetWith(t.Context(), w.pool, w.manager, 0, withLimits(o))
}

// withLimits sets each limit of o that a test leaves at zero to a value that
// the test does not reach. Config always sets them.
func withLimits(o jobs.FleetConnectionOptions) jobs.FleetConnectionOptions {
	if o.Budget == 0 {
		o.Budget = 45 * time.Second
	}
	if o.StopsPerRun == 0 {
		o.StopsPerRun = 1000
	}
	if o.CallTimeout == 0 {
		o.CallTimeout = 20 * time.Second
	}
	if o.ProbeAge == 0 {
		o.ProbeAge = 5 * time.Minute
	}
	if o.FailureMemory == 0 {
		o.FailureMemory = time.Hour
	}
	return o
}

func TestStopRevokedConnections_should_stop_each_running_server(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	a, b := w.row(t, c, "ready", "ref-a", false), w.row(t, c, "ready", "ref-b", false)
	w.revoke(t)

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	assert.Equal(t, []any{true, true, 0}, []any{w.released(t, a), w.released(t, b), len(w.cluster.servers[c])})
}

func TestStopRevokedConnections_should_wait_while_a_row_is_pending(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	id := w.row(t, c, "pending", "", false)
	w.exec(t, `UPDATE game_server_allocations SET requested_at = now() WHERE id = $1`, id)
	w.revoke(t)

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	assert.False(t, w.released(t, id))
}

func TestStopRevokedConnections_should_skip_a_project_whose_grant_returned(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	id := w.row(t, c, "ready", "ref-a", false)

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	assert.Equal(t, []any{false, true}, []any{w.released(t, id), w.cluster.servers[c]["ref-a"]})
}

func TestStopRevokedConnections_should_try_again_after_a_failed_stop(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	id := w.row(t, c, "ready", "ref-a", false)
	w.revoke(t)
	w.cluster.stopErr = fleet.ErrConnectionUnreachable
	require.Error(t, w.sweep(t, jobs.FleetConnectionOptions{}))
	require.False(t, w.released(t, id))
	w.cluster.stopErr = nil

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	assert.True(t, w.released(t, id))
}

// A stop whose answer does not name the connection can never end the row on
// this host: the row is marked after the first such stop, so it does not
// take the stops of each later run, and it waits for the operator release.
func TestStopRevokedConnections_should_not_spend_each_run_on_a_row_whose_stop_answer_is_refused(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	refused := w.row(t, c, "ready", "ref-a", false)
	other := w.row(t, c, "ready", "ref-b", false)
	w.revoke(t)
	w.cluster.block = true // the reconcile lists nothing in this test
	w.cluster.refuse = map[string]bool{"ref-a": true}
	opts := jobs.FleetConnectionOptions{StopsPerRun: 1, Budget: 5 * time.Second}
	_ = w.sweep(t, opts)

	_ = w.sweep(t, opts)

	assert.Equal(t, []bool{false, true}, []bool{w.released(t, refused), w.released(t, other)})
}

func TestStopRevokedConnections_should_stop_at_most_the_stops_of_one_run(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	ids := []int64{w.row(t, c, "ready", "ref-a", false), w.row(t, c, "ready", "ref-b", false), w.row(t, c, "ready", "ref-c", false)}
	w.revoke(t)
	w.cluster.block = true // the reconcile lists nothing in this test

	_ = w.sweep(t, jobs.FleetConnectionOptions{StopsPerRun: 2, Budget: 5 * time.Second})

	n := 0
	for _, id := range ids {
		if w.released(t, id) {
			n++
		}
	}
	assert.Equal(t, 2, n)
}

// A start that commits while the job waits for the project lock is in the
// list that the job reads under the lock.
func TestStopRevokedConnections_should_see_a_row_committed_while_it_waited_for_the_lock(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	w.row(t, c, "ready", "ref-a", false)
	w.revoke(t)
	lock, err := w.raw.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Rollback(context.Background()) })
	_, err = lock.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('fleet_live_alloc_cap', $1))`, w.project)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- w.sweep(t, jobs.FleetConnectionOptions{}) }()
	require.Eventually(t, func() bool {
		var n int
		err := w.raw.QueryRow(context.Background(),
			advisoryWaitsSQL).Scan(&n)
		return err == nil && n == 1
	}, 20*time.Second, 10*time.Millisecond, "the job did not wait for the project lock")
	late := w.row(t, c, "ready", "ref-late", false)

	require.NoError(t, lock.Commit(t.Context()))
	require.NoError(t, <-done)

	assert.True(t, w.released(t, late))
}

func TestReconcile_should_list_the_servers_of_each_connection(t *testing.T) {
	w := newConnWorld(t)
	c1, c2 := w.connection(t, "one"), w.connection(t, "two")
	w.row(t, c1, "ready", "ref-1", false)
	w.row(t, c2, "ready", "ref-2", false)

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	assert.Subset(t, w.cluster.called(), []string{fmt.Sprintf("list:%d", c1), fmt.Sprintf("list:%d", c2)})
}

func TestEndGoneServer_should_use_the_connection_of_the_row(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	id := w.row(t, c, "ready", "ref-gone", true)

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	assert.Equal(t, []any{true, true}, []any{w.released(t, id), contains(w.cluster.called(), fmt.Sprintf("status:%d", c))})
}

// The gRPC client gives a not found answer with no echo as
// ErrConnectionNotUsed; only with the echo is it ErrNotFound, the gone
// server that the cleanup ends. So a plugin without the echo cannot make
// the host release a row.
func TestEndGoneServer_should_keep_the_row_when_the_state_answer_has_no_echo(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	id := w.row(t, c, "ready", "ref-gone", true)
	w.cluster.statusErr = fleet.ErrConnectionNotUsed
	w.cluster.refuse = map[string]bool{"ref-gone": true}

	_ = w.sweep(t, jobs.FleetConnectionOptions{})

	assert.False(t, w.released(t, id))
}

func TestReconcile_should_keep_the_rows_when_the_list_fails(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	id := w.row(t, c, "ready", "ref-gone", true)
	w.cluster.listErr = fleet.ErrConnectionUnreachable

	_ = w.sweep(t, jobs.FleetConnectionOptions{})

	assert.False(t, w.released(t, id))
}

// A start that the plugin did not run on its connection can have a server on
// another cluster: no call goes out with its reference.
func TestReconcile_should_send_no_call_for_a_row_that_did_not_use_its_connection(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	id := w.row(t, c, "failed", "ref-other-cluster", true)
	w.exec(t, `UPDATE game_server_allocations SET metadata = '{"ggscale.dev/connection-not-used": "true"}' WHERE id = $1`, id)
	w.revoke(t)

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	assert.Equal(t, []any{false, false}, []any{w.released(t, id), contains(w.cluster.called(), fmt.Sprintf("stop:%d", c))})
}

func TestSweepFleet_should_end_the_connection_work_at_the_budget(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	w.row(t, c, "ready", "ref-1", false)
	w.cluster.block = true
	done := make(chan struct{})

	go func() {
		_ = w.sweep(t, jobs.FleetConnectionOptions{Budget: time.Second})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection work did not end at the budget")
	}
}

func TestProbeConnections_should_store_the_health_of_a_granted_tenant_only(t *testing.T) {
	w := newConnWorld(t)
	granted := w.connection(t, "own")
	other := w.scalar(t, `INSERT INTO tenants (name) VALUES ('no-grant') RETURNING id`)
	otherProject := w.scalar(t, `INSERT INTO projects (tenant_id, name) VALUES ($1, 'game') RETURNING id`, other)
	oc, err := w.conns.Create(t.Context(), other, fleet.ConnectionCreate{ProjectID: otherProject, Name: "x", Plugin: "fakeconn", Secrets: fleet.Secrets{"token": "tok-JOBMARKER-x"}})
	require.NoError(t, err)

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{Connections: w.admin, ProbesPerRun: 20, Workers: 2, CallTimeout: 5 * time.Second}))

	var classes []*string
	require.NoError(t, w.raw.QueryRow(t.Context(),
		`SELECT array_agg(health_class ORDER BY id) FROM fleet_connections WHERE id IN ($1, $2)`, granted, oc.ID).Scan(&classes))
	require.Len(t, classes, 2)
	assert.Equal(t, []any{"ok", true}, []any{deref(classes[0]), classes[1] == nil})
}

// hangOptions are the settings of a run with a cluster that does not
// answer: short calls, so each part ends long before its third of the
// budget.
func hangOptions(w *connWorld) jobs.FleetConnectionOptions {
	return jobs.FleetConnectionOptions{
		Connections: w.admin, Budget: 6 * time.Second, StopsPerRun: 20, ProbesPerRun: 20,
		Workers: 4, CallTimeout: 300 * time.Millisecond,
	}
}

// A cluster of one tenant that does not answer holds one worker for each of
// its connections, at most half of the workers, for one call timeout: the
// gone row of another tenant is released and its health stored in the same
// run.
func TestSweepConnections_should_serve_another_tenant_in_the_same_run_while_one_cluster_hangs(t *testing.T) {
	w := newConnWorld(t)
	x := w.connection(t, "hanging")
	w.row(t, x, "ready", "ref-x", false)
	w.cluster.hang = map[int64]bool{x: true}
	yTenant, yProject := w.otherTenant(t, "tenant-y")
	y := w.connectionOf(t, yTenant, yProject, "y")
	gone := w.rowOf(t, yTenant, yProject, y, "ready", "ref-y", true)

	_ = w.sweep(t, hangOptions(w))

	assert.Equal(t, []any{true, "ok"}, []any{w.released(t, gone), w.health(t, y)})
}

func TestSweepConnections_should_not_let_four_hanging_connections_delay_another_tenant(t *testing.T) {
	w := newConnWorld(t)
	w.cluster.hang = map[int64]bool{}
	for i := range 4 {
		c := w.connection(t, fmt.Sprintf("hanging-%d", i))
		w.row(t, c, "ready", fmt.Sprintf("ref-%d", i), false)
		w.cluster.hang[c] = true
	}
	w.revoke(t)
	yTenant, yProject := w.otherTenant(t, "tenant-y")
	y := w.connectionOf(t, yTenant, yProject, "y")
	gone := w.rowOf(t, yTenant, yProject, y, "ready", "ref-y", true)
	begin := time.Now()

	_ = w.sweep(t, hangOptions(w))

	// Two waves of two hanging calls of 300ms in each of two parts: about
	// 1.2s, far below the 6s budget.
	assert.Equal(t, []any{true, "ok", true}, []any{w.released(t, gone), w.health(t, y), time.Since(begin) < 3*time.Second})
}

// Each part of the run gets its own third of the budget: a stop that hangs
// with no call timeout uses only the time of the stop part (2s of 6s), and
// the reconcile and the probes of another tenant still run. The run ends at
// the budget and the writes after the last part.
func TestSweepConnections_should_give_each_part_its_own_time(t *testing.T) {
	w := newConnWorld(t)
	x := w.connection(t, "hanging")
	w.row(t, x, "ready", "ref-x", false)
	w.cluster.hang = map[int64]bool{x: true}
	w.revoke(t)
	yTenant, yProject := w.otherTenant(t, "tenant-y")
	y := w.connectionOf(t, yTenant, yProject, "y")
	gone := w.rowOf(t, yTenant, yProject, y, "ready", "ref-y", true)
	opts := hangOptions(w)
	opts.CallTimeout = 0
	begin := time.Now()

	_ = w.sweep(t, opts)

	took := time.Since(begin)
	assert.Equal(t, []any{true, "ok", true, true},
		[]any{w.released(t, gone), w.health(t, y), took >= 2*time.Second, took < 6*time.Second+4*time.Second}, took)
}

// A stop that fails is counted on its row, and the next row of the
// connection is stopped in the same run.
func TestStopRevokedConnections_should_stop_a_later_row_after_a_failed_first_row(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	first := w.row(t, c, "ready", "ref-a", false)
	later := w.row(t, c, "ready", "ref-b", false)
	w.revoke(t)
	w.cluster.stopErrRef = map[string]bool{"ref-a": true}

	_ = w.sweep(t, hangOptions(w))

	assert.Equal(t, []any{false, true, int64(1)},
		[]any{w.released(t, first), w.released(t, later), w.scalar(t, `SELECT stop_failures FROM game_server_allocations WHERE id = $1`, first)})
}

// A row whose stop failed comes after the other rows in the next run, so a
// row that always fails does not take the stops of each run.
func TestStopRevokedConnections_should_try_a_row_that_failed_after_the_others(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	first := w.row(t, c, "ready", "ref-a", false)
	later := w.row(t, c, "ready", "ref-b", false)
	w.revoke(t)
	w.cluster.block = true // the reconcile lists nothing in this test
	w.cluster.stopErrRef = map[string]bool{"ref-a": true}
	opts := jobs.FleetConnectionOptions{StopsPerRun: 1, Budget: 3 * time.Second}
	_ = w.sweep(t, opts)
	require.False(t, w.released(t, later))

	_ = w.sweep(t, opts)

	assert.Equal(t, []bool{false, true}, []bool{w.released(t, first), w.released(t, later)})
}

// flipGrant answers false to the first grant read and true to each later
// read: the grant returns between the read with no lock and the read under
// the project lock.
type flipGrant struct {
	mu    sync.Mutex
	reads int
}

func (g *flipGrant) FeatureGrantedTx(context.Context, pgx.Tx, int64, int64, rbac.Feature) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reads++
	return g.reads > 1, nil
}

func TestStopRevokedConnections_should_not_stop_when_the_grant_returns_before_the_lock(t *testing.T) {
	w := newConnWorld(t)
	c := w.connection(t, "own")
	id := w.row(t, c, "ready", "ref-a", false)

	_ = w.sweep(t, jobs.FleetConnectionOptions{Grants: &flipGrant{}})

	assert.Equal(t, []any{false, false}, []any{w.released(t, id), contains(w.cluster.called(), fmt.Sprintf("stop:%d", c))})
}

// After a grant removal, a row whose server can run with no reference (a
// failed start that may run) is stopped by its label.
func TestStopRevokedConnections_should_stop_a_row_with_no_reference_by_its_label(t *testing.T) {
	w := newConnWorld(t)
	w.cluster.labels = true
	c := w.connection(t, "own")
	id := w.row(t, c, "failed", "", false)
	w.exec(t, `UPDATE game_server_allocations SET metadata = '{"ggscale.dev/resolution-id": "mm_lost"}' WHERE id = $1`, id)
	w.revoke(t)
	w.cluster.block = true // the reconcile lists nothing in this test

	_ = w.sweep(t, jobs.FleetConnectionOptions{Budget: 3 * time.Second})

	assert.Equal(t, []any{true, true}, []any{w.released(t, id), contains(w.cluster.called(), fmt.Sprintf("cleanup-mm_lost:%d", c))})
}

// A pending row whose start is stale is ended by its label on the connection
// of the row.
func TestReconcile_should_end_a_stale_pending_row_by_its_label(t *testing.T) {
	w := newConnWorld(t)
	w.cluster.labels = true
	c := w.connection(t, "own")
	id := w.row(t, c, "pending", "", false)
	w.exec(t, `UPDATE game_server_allocations SET metadata = '{"ggscale.dev/resolution-id": "mm_stale"}' WHERE id = $1`, id)

	require.NoError(t, w.sweep(t, jobs.FleetConnectionOptions{}))

	assert.Equal(t, []any{true, true}, []any{w.released(t, id), contains(w.cluster.called(), fmt.Sprintf("cleanup-mm_stale:%d", c))})
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
