//go:build integration

package managementapi_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

const connectionsPath = "/v1/project/fleet-connections"

// connPlugin is a project plugin that serves connections. It records each
// test call and the secret values that the call got.
type connPlugin struct {
	fakeBackend
	mu     sync.Mutex
	tests  int
	seen   []string
	result fleet.TestResult
	err    error
}

func (p *connPlugin) Name() string { return "plugin:fakeconn" }

func (p *connPlugin) ConnectionFields() ([]fleet.ConnectionField, error) { return p.Fields(), nil }

func (p *connPlugin) Fields() []fleet.ConnectionField {
	return []fleet.ConnectionField{
		{Key: "endpoint", Label: "Endpoint", Type: fleet.FieldText, Required: true},
		{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true},
		{Key: "ca_key", Label: "CA key", Type: fleet.FieldSecret},
	}
}

func (p *connPlugin) TestConnection(_ context.Context, conn *fleet.Connection) (fleet.TestResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tests++
	for _, v := range conn.Secrets {
		p.seen = append(p.seen, v)
	}
	return p.result, p.err
}

func (p *connPlugin) ForgetConnection(context.Context, int64) error { return nil }

func (p *connPlugin) set(res fleet.TestResult, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.result, p.err = res, err
}

func (p *connPlugin) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tests
}

func (p *connPlugin) secrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

// connFixture is the fleet fixture with a connection admin over the real
// tables and the real grant reads. Tenants A and B have the
// dedicated_servers, fleet_plugin_backend and fleet_connections grants.
type connFixture struct {
	*fixture
	plugin *connPlugin
	conns  *fleet.ConnectionStore
	ownerB int64 // owner of tenant B
}

func newConnFixture(t *testing.T, testsPerMinute int) *connFixture {
	t.Helper()
	cf := &connFixture{plugin: &connPlugin{result: fleet.TestResult{Reachable: true, CredentialsOK: true}}}
	f := newFixtureWith(t, func(d *httpapi.Deps) {
		d.ControlPanel.FleetEnabled = true
		key := make([]byte, 32)
		_, err := rand.Read(key)
		require.NoError(t, err)
		cipher, err := secretseal.NewDataCipher(key)
		require.NoError(t, err)
		cf.conns, err = fleet.NewConnectionStore(d.Pool, cipher)
		require.NoError(t, err)
		backends := map[string]fleet.Backend{"plugin:fakeconn": cf.plugin}
		admin := fleet.NewConnectionAdmin(cf.conns, fleet.ConnectionAdminOptions{
			Plugins: backends, Grants: d.RBAC, TestsPerMinute: testsPerMinute, TestTimeout: 5 * time.Second,
		})
		d.Fleet = fleet.NewManager(fleet.NewPostgresStore(d.Pool), fleet.NewPostgresFleetStore(d.Pool, nil), fakeBackend{},
			fleet.ManagerOptions{MaxCapacity: 5, Grants: testgrants.Allow{}, ProjectBackends: backends, Connections: cf.conns, ConnectionAdmin: admin})
	})
	cf.fixture = f
	cf.ownerB = f.user("owner-b@example.com", f.tenantB, "owner")
	for _, tenantID := range []int64{f.tenantA, f.tenantB} {
		f.exec(`INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES
			($1, 'dedicated_servers', true), ($1, 'fleet_plugin_backend', true), ($1, 'fleet_connections', true)`, tenantID)
	}
	return cf
}

// connection stores a connection of the project with the token secret. It
// runs no test and uses no test budget.
func (cf *connFixture) connection(tenantID, projectID int64, name, token string) int64 {
	cf.t.Helper()
	c, err := cf.conns.Create(context.Background(), tenantID, fleet.ConnectionCreate{
		ProjectID: projectID, Name: name, Plugin: "fakeconn",
		Settings: map[string]string{"endpoint": "https://k8s.example.test"}, Secrets: fleet.Secrets{"token": token},
	})
	require.NoError(cf.t, err)
	return c.ID
}

// tokenFor is a token with the scopes for the project, made by the owner of
// its tenant.
func (cf *connFixture) tokenFor(projectID int64, scopes ...string) string {
	cf.t.Helper()
	tenantID, creator := cf.tenantA, cf.ownerID
	if projectID == cf.projectC {
		tenantID, creator = cf.tenantB, cf.ownerB
	}
	tok, _ := cf.token(tenantID, projectID, creator, scopes, time.Hour)
	return tok
}

// connScopes are the scopes of the three connection routes: the read of
// the list and the health, and the test.
var connScopes = []string{managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetConnectionsTest}

func healthPath(id int64) string { return connectionsPath + "/" + fmt.Sprint(id) + "/health" }

func testPath(id int64) string { return connectionsPath + "/" + fmt.Sprint(id) + "/test" }

// readAll sends the list, the health read and the test of id with tok and
// returns the three statuses.
func (cf *connFixture) readAll(tok string, id int64) []int {
	cf.t.Helper()
	return []int{
		cf.do(tok, http.MethodGet, connectionsPath, "").status,
		cf.do(tok, http.MethodGet, healthPath(id), "").status,
		cf.do(tok, http.MethodPost, testPath(id), "").status,
	}
}

func TestFleetConnectionAPI_should_refuse_without_scope_and_across_projects(t *testing.T) {
	forbidden := []int{http.StatusForbidden, http.StatusForbidden, http.StatusForbidden}

	t.Run("should_refuse_a_token_without_the_scope", func(t *testing.T) {
		cf := newConnFixture(t, 1)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")

		got := cf.readAll(cf.tokenFor(cf.projectA, managementtoken.ScopeFleetRead, managementtoken.ScopeFleetWrite), id)
		calls := cf.plugin.calls()
		owner := cf.do(cf.tokenFor(cf.projectA, connScopes...), http.MethodPost, testPath(id), "").status

		assert.Equal(t, []any{forbidden, 0, http.StatusOK}, []any{got, calls, owner})
	})

	for _, c := range []struct {
		name    string
		project func(*connFixture) (tenantID, projectID int64)
	}{
		{"should_answer_404_to_another_project_of_the_tenant", func(cf *connFixture) (int64, int64) { return cf.tenantA, cf.projectB }},
		{"should_answer_404_to_another_tenant", func(cf *connFixture) (int64, int64) { return cf.tenantB, cf.projectC }},
	} {
		t.Run(c.name, func(t *testing.T) {
			cf := newConnFixture(t, 1)
			id := cf.connection(cf.tenantA, cf.projectA, "owner-connection", "tok-a")
			tenantID, projectID := c.project(cf)
			own := cf.connection(tenantID, projectID, "own-connection", "tok-own")
			tok := cf.tokenFor(projectID, connScopes...)

			list := cf.do(tok, http.MethodGet, connectionsPath, "")
			health := cf.do(tok, http.MethodGet, healthPath(id), "")
			test := cf.do(tok, http.MethodPost, testPath(id), "")
			missing := cf.do(tok, http.MethodPost, testPath(999999), "")
			calls := cf.plugin.calls()
			ownTest := cf.do(tok, http.MethodPost, testPath(own), "").status

			// The answer for the id of the owner is the answer for an id
			// that does not exist, and no plugin call or test budget was
			// used: the caller's own test still passes with a limit of 1.
			assert.Equal(t,
				[]any{http.StatusOK, false, true, http.StatusNotFound, http.StatusNotFound, missing.raw, 0, http.StatusOK},
				[]any{list.status, strings.Contains(list.raw, "owner-connection"), strings.Contains(list.raw, "own-connection"),
					health.status, test.status, test.raw, calls, ownTest},
				list.raw)
		})
	}

	// A tenant admin has (project, manage) but not (fleet_connection, read).
	t.Run("should_refuse_a_creator_without_the_connection_read_pair", func(t *testing.T) {
		cf := newConnFixture(t, 1)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
		admin := cf.user("admin@example.com", cf.tenantA, "admin")
		tok, _ := cf.token(cf.tenantA, cf.projectA, admin, connScopes, time.Hour)

		got := cf.readAll(tok, id)
		calls := cf.plugin.calls()
		owner := cf.do(cf.tokenFor(cf.projectA, connScopes...), http.MethodPost, testPath(id), "").status

		assert.Equal(t, []any{forbidden, 0, http.StatusOK}, []any{got, calls, owner})
	})

	for _, grant := range []string{"dedicated_servers", "fleet_connections"} {
		t.Run("should_refuse_without_the_"+grant+"_grant", func(t *testing.T) {
			cf := newConnFixture(t, 1)
			id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
			cf.exec(`UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = $2`, cf.tenantA, grant)

			got := cf.readAll(cf.tokenFor(cf.projectA, connScopes...), id)

			assert.Equal(t, []any{forbidden, 0}, []any{got, cf.plugin.calls()})
		})
	}

	t.Run("should_have_no_write_route", func(t *testing.T) {
		cf := newConnFixture(t, 1)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
		tok := cf.tokenFor(cf.projectA, managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetConnectionsTest, managementtoken.ScopeFleetWrite)
		body := `{"name":"x","plugin":"fakeconn","settings":{},"secrets":{}}`
		one := connectionsPath + "/" + fmt.Sprint(id)

		got := []int{
			cf.do(tok, http.MethodPost, connectionsPath, body).status,
			cf.do(tok, http.MethodPut, one, body).status,
			cf.do(tok, http.MethodPatch, one, body).status,
			cf.do(tok, http.MethodDelete, one, "").status,
		}

		for _, status := range got {
			assert.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, status, got)
		}
		assert.Equal(t, 1, cf.count(`SELECT count(*) FROM fleet_connections WHERE deleted_at IS NULL`))
	})
}

// The test sends the stored credentials to the backend, stores the health
// and uses the test budget, so it needs its own scope. The read scope
// lists and reads the health only, and the test scope runs the test only.
func TestFleetConnectionAPI_should_keep_the_test_apart_from_the_read(t *testing.T) {
	read, test := managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetConnectionsTest

	// The budget is one test: the test of the owner after the refusal
	// passes only when the refusal used none of it.
	t.Run("should_refuse_the_test_to_a_token_with_only_the_read_scope", func(t *testing.T) {
		cf := newConnFixture(t, 1)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")

		got := cf.readAll(cf.tokenFor(cf.projectA, read), id)
		calls := cf.plugin.calls()
		health := cf.do(cf.tokenFor(cf.projectA, read), http.MethodGet, healthPath(id), "")
		owner := cf.do(cf.tokenFor(cf.projectA, test), http.MethodPost, testPath(id), "").status

		assert.Equal(t,
			[]any{[]int{http.StatusOK, http.StatusOK, http.StatusForbidden}, 0, "", nil, float64(1), http.StatusOK},
			[]any{got, calls, health.body["health_class"], health.body["health_checked_at"], health.body["version"], owner},
			health.raw)
	})

	t.Run("should_run_only_the_test_with_only_the_test_scope", func(t *testing.T) {
		cf := newConnFixture(t, 0)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")

		got := cf.readAll(cf.tokenFor(cf.projectA, test), id)

		assert.Equal(t, []any{[]int{http.StatusForbidden, http.StatusForbidden, http.StatusOK}, 1}, []any{got, cf.plugin.calls()})
	})

	t.Run("should_run_the_three_routes_with_both_scopes", func(t *testing.T) {
		cf := newConnFixture(t, 0)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")

		got := cf.readAll(cf.tokenFor(cf.projectA, read, test), id)

		assert.Equal(t, []int{http.StatusOK, http.StatusOK, http.StatusOK}, got)
	})

	// A tenant admin who is a fleet operator has (fleet_connection, read)
	// but not manage, so the connection page refuses the test too.
	t.Run("should_refuse_the_test_to_a_token_of_a_fleet_operator", func(t *testing.T) {
		cf := newConnFixture(t, 0)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
		operator := cf.user("operator@example.com", cf.tenantA, "admin")
		require.NoError(t, cf.authz.AddControlPanelRole(operator, cf.tenantA, rbac.RoleFleetOperator))
		tok, _ := cf.token(cf.tenantA, cf.projectA, operator, []string{read, test}, time.Hour)

		got := cf.readAll(tok, id)

		assert.Equal(t, []any{[]int{http.StatusOK, http.StatusOK, http.StatusForbidden}, 0}, []any{got, cf.plugin.calls()})
	})
}

func TestFleetConnectionAPI_list_should_show_settings_secret_keys_health_and_version(t *testing.T) {
	cf := newConnFixture(t, 0)
	id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
	tok := cf.tokenFor(cf.projectA, connScopes...)
	require.Equal(t, http.StatusOK, cf.do(tok, http.MethodPost, testPath(id), "").status)

	got := cf.do(tok, http.MethodGet, connectionsPath, "")

	rows, _ := got.body["connections"].([]any)
	require.Len(t, rows, 1, got.raw)
	row := rows[0].(map[string]any)
	_, checked := row["health_checked_at"].(string)
	assert.Equal(t,
		[]any{float64(id), "main", "fakeconn", map[string]any{"endpoint": "https://k8s.example.test"},
			[]any{map[string]any{"key": "ca_key", "set": false}, map[string]any{"key": "token", "set": true}}, "ok", true, float64(1)},
		[]any{row["id"], row["name"], row["plugin"], row["settings"], row["secrets"], row["health_class"], checked, row["version"]},
		got.raw)
}

func TestFleetConnectionAPI_list_should_page_by_id(t *testing.T) {
	cf := newConnFixture(t, 0)
	first := cf.connection(cf.tenantA, cf.projectA, "b-first", "tok-1")
	second := cf.connection(cf.tenantA, cf.projectA, "a-second", "tok-2")
	tok := cf.tokenFor(cf.projectA, connScopes...)

	page1 := cf.do(tok, http.MethodGet, connectionsPath+"?limit=1", "")
	cursor, _ := page1.body["next_cursor"].(string)
	page2 := cf.do(tok, http.MethodGet, connectionsPath+"?limit=1&cursor="+cursor, "")

	ids := func(r response) []any {
		var out []any
		rows, _ := r.body["connections"].([]any)
		for _, row := range rows {
			out = append(out, row.(map[string]any)["id"])
		}
		return out
	}
	_, more := page2.body["next_cursor"]
	assert.Equal(t, []any{[]any{float64(first)}, []any{float64(second)}, false},
		[]any{ids(page1), ids(page2), more}, page1.raw+page2.raw)
}

func TestFleetConnectionAPI_health_should_return_the_stored_health(t *testing.T) {
	cf := newConnFixture(t, 0)
	id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
	tok := cf.tokenFor(cf.projectA, connScopes...)
	before := cf.do(tok, http.MethodGet, healthPath(id), "")
	cf.plugin.set(fleet.TestResult{Reachable: true}, nil)
	cf.do(tok, http.MethodPost, testPath(id), "")

	after := cf.do(tok, http.MethodGet, healthPath(id), "")

	_, checked := after.body["health_checked_at"].(string)
	assert.Equal(t,
		[]any{http.StatusOK, float64(id), "", nil, http.StatusOK, "credentials", true},
		[]any{before.status, before.body["connection_id"], before.body["health_class"], before.body["health_checked_at"],
			after.status, after.body["health_class"], checked},
		before.raw+after.raw)
}

func TestFleetConnectionAPI_test_should_answer_200_when_the_test_passes(t *testing.T) {
	cf := newConnFixture(t, 0)
	id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")

	got := cf.do(cf.tokenFor(cf.projectA, connScopes...), http.MethodPost, testPath(id), "")

	assert.Equal(t, []any{http.StatusOK, true, "ok", 1}, []any{got.status, got.body["passed"], got.body["health_class"], cf.plugin.calls()}, got.raw)
}

func TestFleetConnectionAPI_should_map_each_error_to_its_status(t *testing.T) {
	t.Run("should_answer_404_for_a_missing_connection", func(t *testing.T) {
		cf := newConnFixture(t, 0)
		tok := cf.tokenFor(cf.projectA, connScopes...)

		got := []int{cf.do(tok, http.MethodGet, healthPath(999999), "").status, cf.do(tok, http.MethodPost, testPath(999999), "").status}

		assert.Equal(t, []int{http.StatusNotFound, http.StatusNotFound}, got)
	})

	t.Run("should_answer_404_for_a_deleted_connection", func(t *testing.T) {
		cf := newConnFixture(t, 0)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
		cf.exec(`UPDATE fleet_connections SET deleted_at = now(), credentials = '{}', version = version + 1 WHERE id = $1`, id)
		tok := cf.tokenFor(cf.projectA, connScopes...)

		got := []int{cf.do(tok, http.MethodGet, healthPath(id), "").status, cf.do(tok, http.MethodPost, testPath(id), "").status}

		assert.Equal(t, []any{[]int{http.StatusNotFound, http.StatusNotFound}, 0}, []any{got, cf.plugin.calls()})
	})

	// The route check reads the grant from the cache; the test reads it
	// again with no cache and stops.
	t.Run("should_answer_403_when_the_grant_is_removed_after_the_cached_read", func(t *testing.T) {
		cf := newConnFixture(t, 0)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
		tok := cf.tokenFor(cf.projectA, connScopes...)
		require.Equal(t, http.StatusOK, cf.do(tok, http.MethodGet, connectionsPath, "").status)
		cf.exec(`UPDATE feature_grants SET enabled = false WHERE tenant_id = $1 AND feature = 'fleet_connections'`, cf.tenantA)

		got := cf.do(tok, http.MethodPost, testPath(id), "")

		assert.Equal(t, []any{http.StatusForbidden, "Fleet connections are not enabled for this Account Tenant.", 0},
			[]any{got.status, got.detail(), cf.plugin.calls()}, got.raw)
	})

	t.Run("should_answer_422_with_the_class_when_the_test_does_not_pass", func(t *testing.T) {
		cf := newConnFixture(t, 0)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
		cf.plugin.set(fleet.TestResult{}, nil)

		got := cf.do(cf.tokenFor(cf.projectA, connScopes...), http.MethodPost, testPath(id), "")

		assert.Equal(t, []any{http.StatusUnprocessableEntity, "The connection test did not pass (unreachable). " + fleet.ErrConnectionUnreachable.Error()},
			[]any{got.status, got.detail()}, got.raw)
	})

	// A stored credential that this server cannot open (here copied from
	// another connection) is no test: 503, and no plugin call.
	t.Run("should_answer_503_for_a_credential_that_does_not_open", func(t *testing.T) {
		cf := newConnFixture(t, 0)
		a := cf.connection(cf.tenantA, cf.projectA, "a", "tok-a")
		b := cf.connection(cf.tenantA, cf.projectA, "b", "tok-b")
		cf.exec(`UPDATE fleet_connections SET credentials = (SELECT credentials FROM fleet_connections WHERE id = $1) WHERE id = $2`, a, b)

		got := cf.do(cf.tokenFor(cf.projectA, connScopes...), http.MethodPost, testPath(b), "")

		assert.Equal(t, []any{http.StatusServiceUnavailable, 0}, []any{got.status, cf.plugin.calls()}, got.raw)
	})

	t.Run("should_answer_429_when_the_test_limit_is_used", func(t *testing.T) {
		cf := newConnFixture(t, 1)
		id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
		tok := cf.tokenFor(cf.projectA, connScopes...)

		first := cf.do(tok, http.MethodPost, testPath(id), "").status
		second := cf.do(tok, http.MethodPost, testPath(id), "")

		assert.Equal(t, []any{http.StatusOK, http.StatusTooManyRequests, 1}, []any{first, second.status, cf.plugin.calls()}, second.raw)
	})
}

// The marker secret must be in no answer of the three routes, in no error
// answer, and in no log line, while the plugin does get it.
func TestFleetConnectionAPI_list_should_not_return_a_secret(t *testing.T) {
	marker := "MARKER-" + fmt.Sprint(time.Now().UnixNano())
	cf := newConnFixture(t, 0)
	logs := captureLogs(t)
	slog.Info("fleet connection log capture is on")
	id := cf.connection(cf.tenantA, cf.projectA, "main", marker)
	other := cf.connection(cf.tenantB, cf.projectC, "other", marker+"-other")
	tok := cf.tokenFor(cf.projectA, connScopes...)
	var outputs []string
	var statuses []int
	send := func(method, path string) {
		got := cf.do(tok, method, path, "")
		outputs = append(outputs, got.raw)
		statuses = append(statuses, got.status)
	}

	send(http.MethodGet, connectionsPath)
	send(http.MethodGet, healthPath(id))
	send(http.MethodPost, testPath(id))
	cf.plugin.set(fleet.TestResult{}, errors.New("401 Unauthorized: token "+marker+" refused by https://10.0.0.9"))
	send(http.MethodPost, testPath(id))
	cf.plugin.set(fleet.TestResult{Reachable: true, CredentialsOK: true, MissingPermissions: []string{marker}}, nil)
	send(http.MethodPost, testPath(id))
	send(http.MethodGet, healthPath(other))
	send(http.MethodPost, testPath(other))
	send(http.MethodGet, healthPath(999999))
	tok = cf.tokenFor(cf.projectA)
	send(http.MethodGet, connectionsPath)
	slog.Info("fleet connection log capture is done")
	outputs = append(outputs, logs.String())

	assert.Equal(t, []int{200, 200, 200, 422, 422, 404, 404, 404, 403}, statuses)
	assert.Contains(t, cf.plugin.secrets(), marker, "the plugin must get the secret, or the test proves nothing")
	require.Contains(t, logs.String(), "fleet connection log capture is on")
	require.Contains(t, logs.String(), "fleet connection log capture is done")
	for i, out := range outputs {
		assert.NotContains(t, out, marker, "output %d", i)
		assert.NotContains(t, out, "10.0.0.9", "output %d", i)
	}
}

func TestManagementTools_should_not_list_a_fleet_connection_tool(t *testing.T) {
	cf := newConnFixture(t, 0)
	scopes := []string{}
	for _, s := range managementtoken.Scopes {
		scopes = append(scopes, s.Scope)
	}
	tok := cf.tokenFor(cf.projectA, scopes...)
	require.Equal(t, http.StatusOK, cf.do(tok, http.MethodGet, connectionsPath, "").status, "the routes must work for this token")

	_, out := cf.post(tok, toolsList)

	names := toolNames(out)
	require.Contains(t, names, "list_fleets", "the fleet tools must be listed, or the test proves nothing")
	for _, name := range names {
		assert.NotContains(t, name, "connection")
	}
}

// A call of the row name is refused as an unknown tool and runs no test.
func TestManagementTools_should_refuse_a_call_of_a_fleet_connection_row(t *testing.T) {
	cf := newConnFixture(t, 0)
	id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
	tok := cf.tokenFor(cf.projectA, connScopes...)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"test_fleet_connection","arguments":{"connection_id":%d}}}`, id)

	_, out := cf.post(tok, body)

	_, refused := out["error"]
	assert.Equal(t, []any{true, 0}, []any{refused, cf.plugin.calls()}, fmt.Sprint(out))
}

// connectionFleet adds a fleet on the connection, or a platform default
// fleet when connID is 0.
func (cf *connFixture) connectionFleet(name string, connID int64) int64 {
	cf.t.Helper()
	if connID == 0 {
		return cf.fleet(cf.projectA, name)
	}
	return cf.scalar(`INSERT INTO fleets (tenant_id, project_id, name, backend, config, connection_id)
		VALUES ($1, $2, $3, 'plugin:fakeconn', '{}', $4) RETURNING id`, cf.tenantA, cf.projectA, name, connID)
}

func TestFleets_should_show_the_connection_id_of_each_fleet(t *testing.T) {
	cf := newConnFixture(t, 0)
	conn := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
	onConn := cf.connectionFleet("on-connection", conn)
	platform := cf.connectionFleet("platform", 0)
	tok := cf.tokenFor(cf.projectA, managementtoken.ScopeFleetRead)

	list := cf.do(tok, http.MethodGet, "/v1/project/fleets", "")
	one := cf.do(tok, http.MethodGet, "/v1/project/fleets/"+id(onConn), "")
	other := cf.do(tok, http.MethodGet, "/v1/project/fleets/"+id(platform), "")

	byName := map[string]any{}
	rows, _ := list.body["fleets"].([]any)
	for _, r := range rows {
		m := r.(map[string]any)
		v, present := m["connection_id"]
		byName[m["name"].(string)] = []any{v, present}
	}
	_, present := other.body["connection_id"]
	assert.Equal(t,
		[]any{map[string]any{"on-connection": []any{float64(conn), true}, "platform": []any{nil, true}}, float64(conn), nil, true},
		[]any{byName, one.body["connection_id"], other.body["connection_id"], present},
		list.raw+one.raw+other.raw)
}

func TestFleets_write_should_not_change_the_connection_id(t *testing.T) {
	cf := newConnFixture(t, 0)
	conn := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
	spare := cf.connection(cf.tenantA, cf.projectA, "spare", "tok-b")
	onConn := cf.connectionFleet("on-connection", conn)
	tok := cf.tokenFor(cf.projectA, managementtoken.ScopeFleetRead, managementtoken.ScopeFleetWrite)

	// The same write without connection_id works, so a refusal below comes
	// from connection_id only.
	control := cf.do(tok, http.MethodPut, "/v1/project/fleets/"+id(onConn), `{"name":"renamed"}`)
	moved := cf.do(tok, http.MethodPut, "/v1/project/fleets/"+id(onConn), fmt.Sprintf(`{"name":"renamed-again","connection_id":%d}`, spare))
	cleared := cf.do(tok, http.MethodPut, "/v1/project/fleets/"+id(onConn), `{"name":"renamed-again","connection_id":null}`)
	created := cf.do(tok, http.MethodPost, "/v1/project/fleets",
		fmt.Sprintf(`{"name":"new","backend":"plugin:agones","config":{"fleet_name":"gs"},"connection_id":%d}`, conn))

	assert.Equal(t,
		[]any{http.StatusOK, "renamed", http.StatusUnprocessableEntity, http.StatusUnprocessableEntity, http.StatusUnprocessableEntity, 1, 0},
		[]any{control.status, control.body["name"], moved.status, cleared.status, created.status,
			cf.count(`SELECT count(*) FROM fleets WHERE id = $1 AND connection_id = $2 AND name = 'renamed'`, onConn, conn),
			cf.count(`SELECT count(*) FROM fleets WHERE name = 'new' AND connection_id IS NOT NULL`)},
		control.raw+moved.raw+cleared.raw+created.raw)
}

// An error that a plugin test returns is a 422 with the class that the test
// stores as the health. TestHealthClass and TestConnectionTestError map each
// error; these cases check the path through the API.
func TestFleetConnectionAPI_test_should_answer_422_with_the_stored_class_for_a_plugin_error(t *testing.T) {
	cases := map[string]struct {
		err   error
		class string
	}{
		"plain":            {errors.New("dial tcp 10.0.0.9:443: connection refused"), "plugin"},
		"connection_class": {fleet.ErrConnectionTLS, "tls"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cf := newConnFixture(t, 0)
			id := cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
			tok := cf.tokenFor(cf.projectA, connScopes...)
			cf.plugin.set(fleet.TestResult{}, tc.err)

			// Act
			got := cf.do(tok, http.MethodPost, testPath(id), "")

			// Assert
			health := cf.do(tok, http.MethodGet, healthPath(id), "")
			assert.Equal(t,
				[]any{http.StatusUnprocessableEntity, "The connection test did not pass (" + tc.class + "). " + fleet.ConnectionClassText(tc.class), tc.class},
				[]any{got.status, got.detail(), health.body["health_class"]}, got.raw)
		})
	}
}

// A path id that is not a valid connection id answers a client error that
// does not depend on any row, and calls no plugin.
func TestFleetConnectionAPI_bad_ids_should_answer_a_client_error(t *testing.T) {
	cf := newConnFixture(t, 0)
	cf.connection(cf.tenantA, cf.projectA, "main", "tok-a")
	tok := cf.tokenFor(cf.projectA, connScopes...)
	var bad []string

	// Act
	for _, id := range []string{"0", "-1", "9223372036854775807", "9223372036854775808", "abc", "1.5", "%20", "1e3"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			path := connectionsPath + "/" + id + "/health"
			if method == http.MethodPost {
				path = connectionsPath + "/" + id + "/test"
			}
			if s := cf.do(tok, method, path, "").status; s < 400 || s >= 500 {
				bad = append(bad, fmt.Sprintf("%s %s: %d", method, id, s))
			}
		}
	}

	// Assert
	assert.Equal(t, []any{[]string(nil), 0}, []any{bad, cf.plugin.calls()})
}
