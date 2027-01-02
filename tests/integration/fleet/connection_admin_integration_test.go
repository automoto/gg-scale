//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/netguard"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
)

const replacedToken = "tok-REPLACEDMARKER-77d0"

// adminWorld is the example world with the connection writes.
type adminWorld struct {
	exampleWorld
	admin *fleet.ConnectionAdmin
	actor projectadmin.Actor
}

// startAdminWorld starts the admin world; env goes to the example plugin.
func startAdminWorld(t *testing.T, maxPerProject int, env ...string) adminWorld {
	t.Helper()
	w := startExampleWorld(t, env...)
	var userID int64
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`INSERT INTO control_panel_users (email, email_verified_at) VALUES ('owner@example.test', now()) RETURNING id`).Scan(&userID))
	return adminWorld{exampleWorld: w, actor: projectadmin.Actor{UserID: userID}, admin: fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{
		Plugins:       w.opts.ProjectBackends,
		Grants:        w.authz,
		MaxPerProject: maxPerProject,
		TestTimeout:   10 * time.Second,
		Policy:        netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
	})}
}

func exampleCreate(projectID int64, name string) fleet.ConnectionCreate {
	return fleet.ConnectionCreate{
		ProjectID: projectID, Name: name, Plugin: "example",
		Settings: map[string]string{"api_url": "https://203.0.113.10"},
		Secrets:  fleet.Secrets{"token": exampleToken},
	}
}

func (w adminWorld) create(t *testing.T, name string) *fleet.Connection {
	t.Helper()
	c, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, exampleCreate(w.a1, name), w.actor)
	require.NoError(t, err)
	return c
}

func (w adminWorld) liveConnections(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT count(*) FROM fleet_connections WHERE project_id = $1 AND deleted_at IS NULL`, w.a1).Scan(&n))
	return n
}

// insertRow stores an allocation row on the connection as the migration role,
// with a deleted fleet, so no live fleet uses the connection.
func (w adminWorld) insertRow(t *testing.T, connID int64, status string, released bool) int64 {
	t.Helper()
	ctx := context.Background()
	var fleetID, id int64
	require.NoError(t, w.owner.QueryRow(ctx,
		`INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id, deleted_at)
		 VALUES ($1, $2, 'row-fleet-' || nextval('fleets_id_seq'), 'plugin:example', $3, now()) RETURNING id`,
		w.tenantA, w.a1, connID).Scan(&fleetID))
	require.NoError(t, w.owner.QueryRow(ctx,
		`INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, connection_id, released_at)
		 VALUES ($1, $2, $3, 'plugin:example', 'ref-1', $4::allocation_status, $5, CASE WHEN $6 THEN now() END) RETURNING id`,
		w.tenantA, w.a1, fleetID, status, connID, released).Scan(&id))
	return id
}

// holdLock takes the project lock of a1 in a transaction of the migration
// role and returns it open.
func (d connectionsDB) holdLock(t *testing.T) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := d.owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('fleet_live_alloc_cap', $1))`, d.a1)
	require.NoError(t, err)
	return tx
}

// waitForLockWaits returns when n statements of the app role wait for an
// advisory lock.
func (d connectionsDB) waitForLockWaits(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var got int
		err := d.owner.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&got)
		return err == nil && got == n
	}, 20*time.Second, 10*time.Millisecond, "the write did not wait for the project lock")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

func countErr(errs []error, target error) int {
	n := 0
	for _, err := range errs {
		if errors.Is(err, target) {
			n++
		}
	}
	return n
}

func TestCreateConnection_should_save_after_the_test_passed(t *testing.T) {
	w := startAdminWorld(t, 5)

	c, res, err := w.admin.CreateConnection(context.Background(), w.tenantA, exampleCreate(w.a1, "own"), w.actor)

	require.NoError(t, err)
	assert.Equal(t, []any{true, []string{"token"}, 1}, []any{res.Passed(), c.SecretKeys, w.liveConnections(t)})
}

func TestCreateConnection_should_write_an_audit_row_with_keys_only(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	var payload string
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT payload::text FROM platform_audit_log WHERE action = 'fleet_connection.create' AND target = $1`, itoa(c.ID)).Scan(&payload))

	assert.Equal(t, []any{true, true, false}, []any{
		containsAll(payload, `"secret_keys": ["token"]`, `"setting_keys": ["api_url"]`), containsAll(payload, `"plugin": "example"`),
		containsAll(payload, exampleToken)})
}

func TestCreateConnection_should_not_save_when_the_test_fails(t *testing.T) {
	w := startAdminWorld(t, 5)
	in := exampleCreate(w.a1, "own")
	in.Settings["api_url"] = "https://203.0.113.10/fail/credentials"

	_, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)

	assert.Equal(t, []any{true, 0}, []any{err != nil, w.liveConnections(t)})
}

func TestCreateConnection_should_refuse_when_no_plugin_is_allowed(t *testing.T) {
	w := startAdminWorld(t, 5)
	admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{Grants: w.authz})

	_, _, err := admin.CreateConnection(context.Background(), w.tenantA, exampleCreate(w.a1, "own"), w.actor)

	assert.ErrorIs(t, err, fleet.ErrPluginNotAllowed)
}

func TestCreateConnection_should_refuse_without_the_grant(t *testing.T) {
	w := startAdminWorld(t, 5)
	w.asOwner(t, `UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'fleet_connections'`, w.tenantA)

	_, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, exampleCreate(w.a1, "own"), w.actor)

	assert.Equal(t, []any{true, 0}, []any{assert.ErrorIs(t, err, fleet.ErrFeatureRevoked), w.liveConnections(t)})
}

// countingResolver counts the address lookups of a connection check.
type countingResolver struct{ n *atomic.Int32 }

func (r countingResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	r.n.Add(1)
	return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
}

// beforeCallCase is a write or a test that the admin refuses before any
// call. arrange sets up the refusal and returns the connection that run
// uses; refused tells the expected error.
type beforeCallCase struct {
	arrange func(t *testing.T, w adminWorld, c *fleet.Connection) *fleet.Connection
	run     func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error
	refused func(err error) bool
}

// Each refusal comes before the address lookup, the test limit and the
// plugin call: it uses no test budget of the project and causes no call, so
// the plugin never gets a new address or new credentials.
func TestConnectionAdmin_should_refuse_before_any_call(t *testing.T) {
	cases := map[string]beforeCallCase{}

	// A caller for a project of another tenant, or with no grant.
	type call func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error
	calls := map[string]call{
		"create": func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
			in := exampleCreate(c.ProjectID, "second")
			in.Settings["api_url"] = "https://backend.example.net"
			_, _, err := admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)
			return err
		},
		"update": func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
			_, _, err := admin.UpdateConnection(context.Background(), w.tenantA, c.ProjectID, c.ID, c.Version,
				fleet.ConnectionChange{Settings: map[string]string{"api_url": "https://backend.example.net"}}, w.actor)
			return err
		},
		"saved test": func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
			_, err := admin.TestSavedConnection(context.Background(), w.tenantA, c.ProjectID, c.ID)
			return err
		},
		"test of create values": func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
			in := exampleCreate(c.ProjectID, "second")
			in.Settings["api_url"] = "https://backend.example.net"
			_, err := admin.TestCreateValues(context.Background(), w.tenantA, in)
			return err
		},
		"test of change values": func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
			_, err := admin.TestChangeValues(context.Background(), w.tenantA, c.ProjectID, c.ID,
				fleet.ConnectionChange{Settings: map[string]string{"api_url": "https://backend.example.net"}})
			return err
		},
	}
	refusals := map[string]func(t *testing.T, w adminWorld, c *fleet.Connection) *fleet.Connection{
		"project of another tenant": func(_ *testing.T, w adminWorld, c *fleet.Connection) *fleet.Connection {
			other := *c
			other.ProjectID = w.b1
			return &other
		},
		"no grant": func(t *testing.T, w adminWorld, c *fleet.Connection) *fleet.Connection {
			w.asOwner(t, `UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'fleet_connections'`, w.tenantA)
			return c
		},
		// The cache still says on: the check reads the grant with no cache.
		"no dedicated_servers grant, cache on": func(t *testing.T, w adminWorld, c *fleet.Connection) *fleet.Connection {
			on, err := w.authz.FeatureEnabled(context.Background(), w.tenantA, c.ProjectID, rbac.FeatureDedicatedServers)
			require.NoError(t, err)
			require.True(t, on)
			w.asOwner(t, `UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'dedicated_servers'`, w.tenantA)
			return c
		},
	}
	failed := func(err error) bool { return err != nil }
	for callName, run := range calls {
		for refusalName, refuse := range refusals {
			cases[callName+" with "+refusalName] = beforeCallCase{refuse, run, failed}
		}
	}

	// A change of a field that is locked while a server runs, in the save and
	// in the test of the change.
	serverRuns := func(t *testing.T, w adminWorld, c *fleet.Connection) *fleet.Connection {
		w.insertRow(t, c.ID, "ready", false)
		return c
	}
	inUse := func(err error) bool { return errors.Is(err, fleet.ErrConnectionInUse) }
	locked := fleet.ConnectionChange{
		Settings: map[string]string{"api_url": "https://backend.example.net"}, Secrets: fleet.Secrets{"token": replacedToken},
	}
	cases["locked change while a server runs: update"] = beforeCallCase{serverRuns, func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
		_, _, err := admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, locked, w.actor)
		return err
	}, inUse}
	cases["locked change while a server runs: test of change values"] = beforeCallCase{serverRuns, func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
		_, err := admin.TestChangeValues(context.Background(), w.tenantA, w.a1, c.ID, locked)
		return err
	}, inUse}

	// A change of the address never sends a stored secret to the new address:
	// each required secret must be typed again in the same change.
	keep := func(_ *testing.T, _ adminWorld, c *fleet.Connection) *fleet.Connection { return c }
	retype := func(err error) bool { return fieldErrorText(err) == retypeText }
	moved := fleet.ConnectionChange{Settings: map[string]string{"api_url": "https://backend.example.net"}}
	cases["address change with no secret: update"] = beforeCallCase{keep, func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
		_, _, err := admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, moved, w.actor)
		return err
	}, retype}
	cases["address change with no secret: test of change values"] = beforeCallCase{keep, func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
		_, err := admin.TestChangeValues(context.Background(), w.tenantA, w.a1, c.ID, moved)
		return err
	}, retype}

	// A name that a live connection of the project has.
	nameTaken := func(t *testing.T, w adminWorld, c *fleet.Connection) *fleet.Connection {
		w.create(t, "taken")
		return c
	}
	cases["taken name: create"] = beforeCallCase{nameTaken, func(w adminWorld, admin *fleet.ConnectionAdmin, _ *fleet.Connection) error {
		in := exampleCreate(w.a1, "taken")
		in.Settings["api_url"] = "https://backend.example.net"
		_, _, err := admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)
		return err
	}, errorIsNameTaken}
	cases["taken name: rename"] = beforeCallCase{nameTaken, func(w adminWorld, admin *fleet.ConnectionAdmin, c *fleet.Connection) error {
		name := "taken"
		_, _, err := admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
			fleet.ConnectionChange{Name: &name, Settings: map[string]string{"api_url": "https://backend.example.net"}}, w.actor)
		return err
	}, errorIsNameTaken}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			w := startAdminWorld(t, 5)
			c := w.create(t, "own")
			lookups := &atomic.Int32{}
			admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{
				Plugins: w.opts.ProjectBackends, Grants: w.authz, MaxPerProject: 5, TestTimeout: 10 * time.Second,
				TestsPerMinute: 1, Resolver: countingResolver{n: lookups},
				Policy: netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
			})
			target := tc.arrange(t, w, c)
			callsBefore := len(w.calls(t))

			// Act
			err := tc.run(w, admin, target)

			// Assert
			w.asOwner(t, `UPDATE feature_grants SET enabled = true WHERE tenant_id = $1 AND feature IN ('fleet_connections', 'dedicated_servers')`, w.tenantA)
			_, budgetErr := admin.TestSavedConnection(context.Background(), w.tenantA, w.a1, c.ID)
			assert.Equal(t, []any{true, int32(0), callsBefore + 1, nil},
				[]any{tc.refused(err), lookups.Load(), len(w.calls(t)), budgetErr}, err)
		})
	}
}

// A value that is still stored as a setting of a field that the plugin now
// declares secret is never shown.
func TestConnectionAdmin_should_not_show_a_setting_whose_field_is_secret(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.asOwner(t, `UPDATE fleet_connections SET settings = settings || '{"token": "tok-MOVEDMARKER-31c2"}' WHERE id = $1`, c.ID)

	got, err := w.admin.Get(context.Background(), w.tenantA, w.a1, c.ID)
	require.NoError(t, err)
	list, err := w.admin.List(context.Background(), w.tenantA, w.a1)
	require.NoError(t, err)

	require.Len(t, list, 1)
	assert.Equal(t, []map[string]string{{"api_url": "https://203.0.113.10"}, {"api_url": "https://203.0.113.10"}}, []map[string]string{got.Settings, list[0].Settings})
}

func TestUpdateConnection_should_refuse_to_clear_a_required_secret_before_any_call(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{ClearSecrets: []string{"token"}}, w.actor)

	var fe fleet.ConnectionFieldError
	assert.Equal(t, []any{true, 0}, []any{errors.As(err, &fe), len(w.calls(t)) - 1})
}

func TestCreateConnection_should_refuse_a_private_address(t *testing.T) {
	w := startAdminWorld(t, 5)
	in := exampleCreate(w.a1, "own")
	in.Settings["api_url"] = "https://127.0.0.1"

	_, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, in, w.actor)

	var fe fleet.ConnectionFieldError
	assert.ErrorAs(t, err, &fe)
}

// Two creates wait for the project lock that another transaction holds.
// After it ends, the first create takes the last place and the second sees
// the limit.
func TestCreateConnection_should_keep_the_limit_with_two_creates_at_once(t *testing.T) {
	w := startAdminWorld(t, 1)
	lock := w.holdLock(t)
	errs := make(chan error, 2)
	for _, name := range []string{"first", "second"} {
		go func() {
			_, _, err := w.admin.CreateConnection(context.Background(), w.tenantA, exampleCreate(w.a1, name), w.actor)
			errs <- err
		}()
	}
	w.waitForLockWaits(t, 2)

	require.NoError(t, lock.Commit(context.Background()))
	got := []error{<-errs, <-errs}

	assert.Equal(t, []any{1, 1}, []any{countErr(got, fleet.ErrConnectionLimit), w.liveConnections(t)})
}

func TestUpdateConnection_should_replace_a_secret_while_a_server_runs(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.insertRow(t, c.ID, "ready", false)

	updated, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": replacedToken}}, w.actor)
	require.NoError(t, err)
	secrets, err := openStored(t, w.conns, w.tenantA, w.a1, c.ID)

	require.NoError(t, err)
	assert.Equal(t, []any{replacedToken, c.LockedVersion}, []any{secrets["token"], updated.LockedVersion})
}

func TestUpdateConnection_should_bump_the_locked_version_of_a_locked_change(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	updated, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{Settings: map[string]string{"api_url": "https://203.0.113.11"}, Secrets: fleet.Secrets{"token": replacedToken}}, w.actor)

	require.NoError(t, err)
	assert.Equal(t, c.LockedVersion+1, updated.LockedVersion)
}

func TestUpdateConnection_should_refuse_an_old_version(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": replacedToken}}, w.actor)
	require.NoError(t, err)

	_, _, err = w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": exampleToken}}, w.actor)

	assert.ErrorIs(t, err, fleet.ErrConnectionStale)
}

// A change that another write made while this change ran its test is found
// in the transaction: the values that passed the test are not stored over it.
func TestUpdateConnection_should_refuse_a_change_made_during_its_test(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	lock := w.holdLock(t)
	errs := make(chan error, 1)
	go func() {
		_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
			fleet.ConnectionChange{Secrets: fleet.Secrets{"token": replacedToken}}, w.actor)
		errs <- err
	}()
	w.waitForLockWaits(t, 1)
	_, err := lock.Exec(context.Background(), `UPDATE fleet_connections SET version = version + 1 WHERE id = $1`, c.ID)
	require.NoError(t, err)

	require.NoError(t, lock.Commit(context.Background()))

	assert.ErrorIs(t, <-errs, fleet.ErrConnectionStale)
}

func TestUpdateConnection_should_wait_for_the_project_lock(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	lock := w.holdLock(t)
	errs := make(chan error, 1)
	go func() {
		_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
			fleet.ConnectionChange{Settings: map[string]string{"api_url": "https://203.0.113.11"}, Secrets: fleet.Secrets{"token": replacedToken}}, w.actor)
		errs <- err
	}()
	w.waitForLockWaits(t, 1)
	// A start commits its row while the change waits.
	w.insertRow(t, c.ID, "pending", false)

	require.NoError(t, lock.Commit(context.Background()))

	assert.ErrorIs(t, <-errs, fleet.ErrConnectionInUse)
}

func TestUpdateConnection_should_forget_the_connection_after_a_replace(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": replacedToken}}, w.actor)

	require.NoError(t, err)
	assert.Contains(t, w.calls(t), exampleCall{Call: "forget", ConnectionID: c.ID})
}

func TestDeleteConnection_should_refuse_while_a_server_runs(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.insertRow(t, c.ID, "ready", false)

	err := w.admin.DeleteConnection(context.Background(), w.tenantA, w.a1, c.ID, w.actor)

	assert.Equal(t, []any{true, 1}, []any{assert.ErrorIs(t, err, fleet.ErrConnectionInUse), w.liveConnections(t)})
}

func TestDeleteConnection_should_refuse_while_a_failed_row_may_run(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.insertRow(t, c.ID, "failed", false)

	err := w.admin.DeleteConnection(context.Background(), w.tenantA, w.a1, c.ID, w.actor)

	assert.ErrorIs(t, err, fleet.ErrConnectionInUse)
}

func TestDeleteConnection_should_refuse_while_a_fleet_uses_it(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	insertConnectionFleet(t, w.connectionsDB, w.tenantA, w.a1, c.ID)

	err := w.admin.DeleteConnection(context.Background(), w.tenantA, w.a1, c.ID, w.actor)

	assert.ErrorIs(t, err, fleet.ErrConnectionHasFleets)
}

func TestDeleteConnection_should_wait_for_the_project_lock(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	lock := w.holdLock(t)
	errs := make(chan error, 1)
	go func() { errs <- w.admin.DeleteConnection(context.Background(), w.tenantA, w.a1, c.ID, w.actor) }()
	w.waitForLockWaits(t, 1)
	// A start commits its row while the delete waits.
	w.insertRow(t, c.ID, "pending", false)

	require.NoError(t, lock.Commit(context.Background()))

	assert.ErrorIs(t, <-errs, fleet.ErrConnectionInUse)
}

func TestDeleteConnection_should_remove_the_credentials_and_forget(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.insertRow(t, c.ID, "shutdown", true)

	err := w.admin.DeleteConnection(context.Background(), w.tenantA, w.a1, c.ID, w.actor)
	require.NoError(t, err)
	var credentials string
	require.NoError(t, w.owner.QueryRow(context.Background(), `SELECT credentials::text FROM fleet_connections WHERE id = $1`, c.ID).Scan(&credentials))

	assert.Equal(t, []any{"{}", true}, []any{credentials, slices.Contains(w.calls(t), exampleCall{Call: "forget", ConnectionID: c.ID})})
}

func TestTestSavedConnection_should_store_the_health(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")

	_, err := w.admin.TestSavedConnection(context.Background(), w.tenantA, w.a1, c.ID)
	require.NoError(t, err)
	got, err := w.admin.Get(context.Background(), w.tenantA, w.a1, c.ID)

	require.NoError(t, err)
	assert.Equal(t, []any{"ok", true}, []any{got.HealthClass, got.HealthCheckedAt != nil})
}

func TestProbeConnection_should_store_the_class_of_a_failed_test(t *testing.T) {
	w := startAdminWorld(t, 5)
	c := w.create(t, "own")
	w.asOwner(t, `UPDATE fleet_connections SET settings = '{"api_url": "https://203.0.113.10/fail/tls"}' WHERE id = $1`, c.ID)

	probeErr := w.admin.ProbeConnection(context.Background(), w.tenantA, w.a1, c.ID, 5*time.Second)
	got, err := w.admin.Get(context.Background(), w.tenantA, w.a1, c.ID)

	require.NoError(t, err)
	assert.Equal(t, []any{"tls", true}, []any{got.HealthClass, fleet.PluginCallFailed(probeErr)})
}
