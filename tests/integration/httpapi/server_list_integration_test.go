//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/serverlist"
)

// serverListWorld has two API servers with one database, as in production.
type serverListWorld struct {
	t      *testing.T
	c      *cluster
	api    [2]*httptest.Server
	tenant int64
	key    string
}

func newServerListWorld(t *testing.T, limit int) *serverListWorld {
	t.Helper()
	w := &serverListWorld{t: t, c: startCluster(t), key: "list-a"}
	w.tenant, _ = w.addTenant(w.key)
	for i := range w.api {
		w.api[i], _ = newFullStackServerWith(t, w.c, func(d *httpapi.Deps) {
			d.Limiter = branchAllowAllLimiter{}
			d.ServerList = serverlist.New(d.Pool, 15*time.Second, limit)
		})
	}
	return w
}

// addTenant makes a tenant that may use dedicated servers. Its key has the fleet scope.
func (w *serverListWorld) addTenant(key string) (int64, int64) {
	w.t.Helper()
	tenantID, projectID := seedTenantWithAPIKey(w.t, w.c.bootstrapPool, 0, key)
	seedFeatureGrant(w.t, w.c, tenantID, projectID, rbac.FeatureDedicatedServers)
	seedFleetScopedKey(w.t, w.c, tenantID, projectID)
	return tenantID, projectID
}

func (w *serverListWorld) beat(api int, key, fleetName, agonesName string, players int) int {
	w.t.Helper()
	resp, _ := doJSON(w.t, http.MethodPost, w.api[api].URL+"/v1/fleets/heartbeat", key, map[string]any{
		"agones_name": agonesName, "fleet": fleetName, "address": "203.0.113.10:7777",
		"name": agonesName, "current_players": players, "max_players": 16,
	})
	return resp.StatusCode
}

// list returns "name players" of each server that a player sees.
func (w *serverListWorld) list(api int, key, fleetName string) []string {
	w.t.Helper()
	access, _ := anonymousLoginWithID(w.t, w.api[api].URL, key)
	resp, body := authedReq(w.t, http.MethodGet, w.api[api].URL+"/v1/fleets/"+fleetName+"/servers", key, access, nil)
	require.Equal(w.t, http.StatusOK, resp.StatusCode, string(body))
	var got struct {
		Servers []serverlist.Server `json:"servers"`
	}
	require.NoError(w.t, json.Unmarshal(body, &got))
	out := []string{}
	for _, s := range got.Servers {
		out = append(out, fmt.Sprintf("%s %d", s.Name, s.CurrentPlayers))
	}
	return out
}

func (w *serverListWorld) exec(sql string, args ...any) {
	w.t.Helper()
	_, err := w.c.bootstrapPool.Exec(w.t.Context(), sql, args...)
	require.NoError(w.t, err)
}

func TestServerList_should_be_the_same_on_each_api_server(t *testing.T) {
	w := newServerListWorld(t, 1000)
	require.Equal(t, http.StatusNoContent, w.beat(0, w.key, "east", "gs-2", 1))
	require.Equal(t, http.StatusNoContent, w.beat(0, w.key, "east", "gs-1", 1))
	require.Equal(t, http.StatusNoContent, w.beat(1, w.key, "east", "gs-1", 3)) // An update, not a new server.
	require.Equal(t, http.StatusNoContent, w.beat(1, w.key, "west", "gs-9", 1))

	assert.Equal(t, [][]string{{"gs-1 3", "gs-2 1"}, {"gs-1 3", "gs-2 1"}},
		[][]string{w.list(0, w.key, "east"), w.list(1, w.key, "east")})
}

func TestServerList_should_keep_two_servers_whose_joined_names_are_equal(t *testing.T) {
	w := newServerListWorld(t, 1000)
	w.beat(0, w.key, "a", "b:c", 1)
	w.beat(0, w.key, "a:b", "c", 2)

	assert.Equal(t, [][]string{{"b:c 1"}, {"c 2"}}, [][]string{w.list(0, w.key, "a"), w.list(0, w.key, "a:b")})
}

func TestServerList_should_not_show_a_server_of_another_tenant_or_project(t *testing.T) {
	w := newServerListWorld(t, 1000)
	w.addTenant("list-b")
	w.beat(0, w.key, "east", "gs-1", 1)
	w.exec(`INSERT INTO projects (tenant_id, name) VALUES ($1, 'second')`, w.tenant)
	w.exec(`INSERT INTO game_server_heartbeats (tenant_id, project_id, fleet, agones_name, address, name, current_players, max_players)
		SELECT $1, id, 'east', 'gs-2', 'a', 'gs-2', 0, 4 FROM projects WHERE name = 'second'`, w.tenant)

	assert.Equal(t, [][]string{{"gs-1 1"}, {}}, [][]string{w.list(0, w.key, "east"), w.list(0, "list-b", "east")})
}

func TestServerList_should_hide_a_silent_server_and_free_its_place(t *testing.T) {
	w := newServerListWorld(t, 2)
	w.beat(0, w.key, "east", "gs-1", 1)
	w.beat(0, w.key, "east", "gs-2", 1)
	full := w.beat(1, w.key, "east", "gs-3", 1)
	known := w.beat(1, w.key, "east", "gs-2", 2)
	w.exec(`UPDATE game_server_heartbeats SET last_seen_at = now() - interval '16 seconds' WHERE agones_name = 'gs-1'`)

	hidden := w.list(0, w.key, "east")
	free := w.beat(1, w.key, "east", "gs-3", 1)

	assert.Equal(t, []any{429, 204, []string{"gs-2 2"}, 204, []string{"gs-2 2", "gs-3 1"}, 2},
		[]any{full, known, hidden, free, w.list(0, w.key, "east"), countSQL(t, w.c, `SELECT count(*) FROM game_server_heartbeats`)},
		"the row of the silent server is deleted when a new server needs a place")
}

func TestServerList_should_refuse_text_that_the_table_cannot_hold(t *testing.T) {
	w := newServerListWorld(t, 1000)

	assert.Equal(t, []int{400, 400, 204}, []int{
		w.beat(0, w.key, "east", strings.Repeat("n", 257), 1),
		w.beat(0, w.key, "east", "gs\x00", 1),
		w.beat(0, w.key, "east", strings.Repeat("n", 256), 1),
	})
}
