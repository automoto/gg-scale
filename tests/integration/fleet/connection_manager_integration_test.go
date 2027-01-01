//go:build integration

package fleet_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
	"github.com/automoto/gg-scale/internal/rbac"
)

const exampleToken = "tok-MGRMARKER-41c2"

// exampleCall is one line of the call log of the example plugin.
type exampleCall struct {
	Call         string `json:"call"`
	ConnectionID int64  `json:"connection_id"`
}

// exampleWorld is the example plugin as the only project plugin, with no
// platform default, and the grants of both tenants on.
type exampleWorld struct {
	connectionsDB
	conns   *fleet.ConnectionStore
	mgr     *fleet.Manager
	opts    fleet.ManagerOptions
	store   *fleet.PostgresStore
	authz   *rbac.Authorizer
	callLog string
}

func startExampleWorld(t *testing.T, env ...string) exampleWorld {
	t.Helper()
	d := startConnectionsDB(t)
	authz, err := rbac.NewAuthorizerWithOptions(d.app, rbac.Options{FeatureGrantCacheTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(authz.Close)
	for _, tenant := range []int64{d.tenantA, d.tenantB} {
		for _, feature := range []string{"dedicated_servers", "fleet_plugin_backend", "fleet_connections"} {
			d.asOwner(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, $2, true, 'set by the test')`, tenant, feature)
		}
	}
	dir := t.TempDir()
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "ggscale-fleet-example"), "github.com/automoto/gg-scale/examples/ggscale-fleet-example")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build example plugin: %s", out)
	callLog := filepath.Join(t.TempDir(), "calls.jsonl")
	sup, err := fleetplugin.NewSupervisor(fleetplugin.SupervisorConfig{Launch: fleetplugin.LaunchConfig{
		Dir: dir, Name: "example", Env: append([]string{"GGSCALE_EXAMPLE_CALL_LOG=" + callLog}, env...),
		AllowedCIDRs: []string{"10.0.0.0/8"},
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sup.Close() })

	w := exampleWorld{connectionsDB: d, conns: d.store(t), authz: authz, callLog: callLog}
	w.store = fleet.NewPostgresStore(d.app)
	w.store.Grants = authz
	w.opts = fleet.ManagerOptions{
		Clock:                      func(int) time.Duration { return 0 },
		ProjectBackends:            map[string]fleet.Backend{"plugin:example": sup},
		Connections:                w.conns,
		Grants:                     authz,
		ConnectionCallTimeout:      10 * time.Second,
		MaxConnectionCallsInFlight: 2,
	}
	w.mgr = fleet.NewManager(w.store, fleet.NewPostgresFleetStore(d.app, nil), nil, w.opts)
	return w
}

// connection creates an example connection and a fleet on it.
func (w exampleWorld) connection(t *testing.T, tenantID, projectID int64, name string) (connID, fleetID int64) {
	t.Helper()
	c, err := w.conns.Create(context.Background(), tenantID, fleet.ConnectionCreate{
		ProjectID: projectID, Name: name, Plugin: "example",
		Settings: map[string]string{"api_url": "https://203.0.113.10"},
		Secrets:  fleet.Secrets{"token": exampleToken},
	})
	require.NoError(t, err)
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id) VALUES ($1, $2, $3, 'plugin:example', $4) RETURNING id`,
		tenantID, projectID, "fleet-"+name, c.ID).Scan(&fleetID))
	return c.ID, fleetID
}

func (w exampleWorld) allocate(t *testing.T, tenantID, projectID, fleetID int64) (*fleet.Allocation, error) {
	t.Helper()
	return w.mgr.Allocate(db.WithTenant(context.Background(), tenantID), fleet.AllocationRequest{
		TenantID: tenantID, ProjectID: projectID, FleetID: fleetID, Region: "local", Capacity: 1,
	})
}

func (w exampleWorld) calls(t *testing.T) []exampleCall {
	t.Helper()
	raw, err := os.ReadFile(w.callLog) // #nosec G304 -- test temp file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	require.NotContains(t, string(raw), exampleToken)
	var out []exampleCall
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		var c exampleCall
		require.NoError(t, json.Unmarshal(sc.Bytes(), &c))
		out = append(out, c)
	}
	return out
}

func (w exampleWorld) rowConnection(t *testing.T, id fleet.AllocationID) *int64 {
	t.Helper()
	var conn *int64
	require.NoError(t, w.owner.QueryRow(context.Background(), `SELECT connection_id FROM game_server_allocations WHERE id = $1`, int64(id)).Scan(&conn))
	return conn
}

func TestManager_should_start_each_project_on_its_own_connection(t *testing.T) {
	// Arrange
	w := startExampleWorld(t)
	connA, fleetA := w.connection(t, w.tenantA, w.a1, "a")
	connB, fleetB := w.connection(t, w.tenantB, w.b1, "b")

	// Act
	allocA, errA := w.allocate(t, w.tenantA, w.a1, fleetA)
	allocB, errB := w.allocate(t, w.tenantB, w.b1, fleetB)

	// Assert
	require.NoError(t, errors.Join(errA, errB))
	assert.Equal(t,
		[]any{[]exampleCall{{"allocate", connA}, {"allocate", connB}}, connA, connB},
		[]any{w.calls(t), *w.rowConnection(t, allocA.ID), *w.rowConnection(t, allocB.ID)})
}

func TestManager_should_stop_on_the_connection_of_the_row_after_the_fleet_moved(t *testing.T) {
	// Arrange
	w := startExampleWorld(t)
	first, fleetID := w.connection(t, w.tenantA, w.a1, "first")
	second, _ := w.connection(t, w.tenantA, w.a1, "second")
	alloc, err := w.allocate(t, w.tenantA, w.a1, fleetID)
	require.NoError(t, err)
	w.asOwner(t, `UPDATE fleets SET connection_id = $1 WHERE id = $2`, second, fleetID)

	// Act
	err = w.mgr.Deallocate(db.WithTenant(context.Background(), w.tenantA), alloc.ID)

	// Assert
	require.NoError(t, err)
	var stops []int64
	for _, c := range w.calls(t)[1:] {
		stops = append(stops, c.ConnectionID)
	}
	assert.Equal(t, []int64{first, first}, stops, "the deallocate and the label cleanup")
}

// interleaving is a connection store that runs a write between the first read
// of a start and the insert, as another request could.
type interleaving struct {
	*fleet.ConnectionStore
	between func()
}

func (s interleaving) Get(ctx context.Context, projectID, id int64) (*fleet.Connection, error) {
	c, err := s.ConnectionStore.Get(ctx, projectID, id)
	s.between()
	return c, err
}

func TestManager_should_not_start_on_a_connection_written_between_the_reads(t *testing.T) {
	tests := map[string]struct {
		write string
		want  error
	}{
		"deleted":             {`UPDATE fleet_connections SET deleted_at = now(), credentials = '{}', version = version + 1 WHERE id = $1`, fleet.ErrConnectionGone},
		"locked field change": {`UPDATE fleet_connections SET settings = '{"api_url":"https://203.0.113.11"}', locked_version = locked_version + 1, version = version + 1 WHERE id = $1`, fleet.ErrConnectionChanged},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// Arrange
			w := startExampleWorld(t)
			connID, fleetID := w.connection(t, w.tenantA, w.a1, "racing")
			opts := w.opts
			opts.Connections = interleaving{ConnectionStore: w.conns, between: func() { w.asOwner(t, tt.write, connID) }}
			w.mgr = fleet.NewManager(w.store, fleet.NewPostgresFleetStore(w.app, nil), nil, opts)

			// Act
			_, err := w.allocate(t, w.tenantA, w.a1, fleetID)

			// Assert
			var rows int
			require.NoError(t, w.owner.QueryRow(context.Background(), `SELECT count(*) FROM game_server_allocations`).Scan(&rows))
			assert.Equal(t, []any{true, 0, 0, 1}, []any{errors.Is(err, tt.want), len(w.calls(t)), rows, strings.Count(err.Error(), "insert pending")})
		})
	}
}

// A change that is not locked between the reads (a new token) does not stop
// the start, and the plugin gets the version of the second read.
func TestManager_should_start_with_the_connection_of_the_second_read(t *testing.T) {
	// Arrange
	w := startExampleWorld(t)
	connID, fleetID := w.connection(t, w.tenantA, w.a1, "replaced")
	opts := w.opts
	opts.Connections = interleaving{ConnectionStore: w.conns, between: func() {
		w.asOwner(t, `UPDATE fleet_connections SET version = version + 1 WHERE id = $1`, connID)
	}}
	w.mgr = fleet.NewManager(w.store, fleet.NewPostgresFleetStore(w.app, nil), nil, opts)
	var before int64
	require.NoError(t, w.owner.QueryRow(context.Background(), `SELECT version FROM fleet_connections WHERE id = $1`, connID).Scan(&before))

	// Act
	_, err := w.allocate(t, w.tenantA, w.a1, fleetID)

	// Assert
	require.NoError(t, err)
	raw, err := os.ReadFile(w.callLog) // #nosec G304 -- test temp file
	require.NoError(t, err)
	var line struct {
		Version int64 `json:"connection_version"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.SplitN(string(raw), "\n", 2)[0]), &line))
	assert.Equal(t, before+1, line.Version)
}

// A plugin that drops the connection starts a server on its own default.
// The row never becomes ready, keeps the reference and may run, and the
// manager sends no other call: no retry, no cleanup, no stop.
func TestManager_should_keep_a_start_that_did_not_use_the_connection_failed(t *testing.T) {
	// Arrange
	w := startExampleWorld(t, "GGSCALE_EXAMPLE_DROP_CONNECTION=1")
	w.opts.Retries = 3
	w.mgr = fleet.NewManager(w.store, fleet.NewPostgresFleetStore(w.app, nil), nil, w.opts)
	_, fleetID := w.connection(t, w.tenantA, w.a1, "dropped")

	// Act
	_, err := w.allocate(t, w.tenantA, w.a1, fleetID)

	// Assert
	var status, ref string
	var mayRun bool
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT status, coalesce(backend_ref, ''), released_at IS NULL FROM game_server_allocations WHERE project_id = $1`, w.a1).Scan(&status, &ref, &mayRun))
	assert.Equal(t,
		[]any{true, []exampleCall{{"allocate", 0}}, "failed", true, true},
		[]any{errors.Is(err, fleet.ErrConnectionPlugin), w.calls(t), status, ref != "", mayRun})
}
