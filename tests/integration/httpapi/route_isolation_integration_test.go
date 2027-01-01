//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/party"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/relaynode"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/serverlist"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

// Every route with an id in its path is tried by a caller from another project
// of the same tenant and by a caller from another tenant. Both have a key, a
// token and a player with the same rights in their own project, so only the
// isolation can stop them. The owner then sends the same request, which proves
// that the id and the body were valid.
//
// A new route with an id needs a case in isolationCases, or the test fails.

// isolationSide is one caller: a project with all the credentials it can have.
type isolationSide struct {
	key       string
	mgmt      string
	tenantID  int64
	projectID int64
}

type isolationPlayer struct {
	token string
	id    int64
}

type isolationWorld struct {
	t       *testing.T
	c       *cluster
	url     string
	owner   isolationSide
	sibling isolationSide // another project of the owner's tenant
	foreign isolationSide // another tenant
	worker  *matchmaker.Worker
	conns   *fleet.ConnectionStore
}

// isolationCall is the request of the owner. The attackers send the same one
// with their own credentials.
type isolationCall struct {
	path   []any // values of the path parameters, in order
	query  string
	body   any
	header map[string]string
	player isolationPlayer // for a route with a player session
	// bearer replaces the API key or management token of the owner.
	bearer string
	// secret must not be in an answer to an attacker.
	secret string
	// ownName is for a path value that is a name, not an id. The caller can
	// have the same name in its own project, so any status is right.
	ownName bool
	// refusal is the status an attacker gets. 0 means 404.
	refusal int
}

type isolationCase func(w *isolationWorld) isolationCall

type isolationFleetBackend struct{ fleet.Backend }

func (isolationFleetBackend) Name() string { return "plugin:agones" }

func (isolationFleetBackend) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	return nil
}

// isolationConnPlugin is a project plugin whose connection test passes.
type isolationConnPlugin struct{ isolationFleetBackend }

func (isolationConnPlugin) Name() string { return "plugin:fakeconn" }

func (p isolationConnPlugin) ConnectionFields() ([]fleet.ConnectionField, error) {
	return p.Fields(), nil
}

func (isolationConnPlugin) Fields() []fleet.ConnectionField {
	return []fleet.ConnectionField{{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true}}
}

func (isolationConnPlugin) TestConnection(context.Context, *fleet.Connection) (fleet.TestResult, error) {
	return fleet.TestResult{Reachable: true, CredentialsOK: true}, nil
}

func (isolationConnPlugin) ForgetConnection(context.Context, int64) error { return nil }

// isolationFleet is the fleet manager of the world, with a connection admin
// over a project plugin.
func isolationFleet(t *testing.T, d *httpapi.Deps) (*fleet.Manager, *fleet.ConnectionStore) {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	cipher, err := secretseal.NewDataCipher(key)
	require.NoError(t, err)
	conns, err := fleet.NewConnectionStore(d.Pool, cipher)
	require.NoError(t, err)
	backends := map[string]fleet.Backend{"plugin:fakeconn": isolationConnPlugin{}}
	admin := fleet.NewConnectionAdmin(conns, fleet.ConnectionAdminOptions{Plugins: backends, Grants: d.RBAC})
	m := fleet.NewManager(fleet.NewPostgresStore(d.Pool), fleet.NewPostgresFleetStore(d.Pool, nil), isolationFleetBackend{},
		fleet.ManagerOptions{MaxCapacity: 5, Grants: testgrants.Allow{}, ProjectBackends: backends, Connections: conns, ConnectionAdmin: admin})
	return m, conns
}

func newIsolationWorld(t *testing.T) *isolationWorld {
	t.Helper()
	c := startCluster(t)
	w := &isolationWorld{t: t, c: c}
	srv, _ := newFullStackServerWith(t, c, func(d *httpapi.Deps) {
		queue := matchmaker.NewPGQueue(d.Pool)
		w.worker = matchmaker.NewWorker(queue, nil, nil, matchmaker.WorkerConfig{})
		w.owner = w.side(d.RBAC, "owner", 0)
		w.sibling = w.side(d.RBAC, "sibling", w.owner.tenantID)
		w.foreign = w.side(d.RBAC, "foreign", 0)
		d.Limiter = branchAllowAllLimiter{}
		d.Matchmaker = queue
		d.PartyEnqueueEnabled = true
		d.MatchmakerTicketTTL = time.Minute
		d.ServerList = serverlist.New(d.Pool, time.Minute, 1000)
		d.RelayNodeAdmin = relaynode.NewStore(d.Pool)
		d.PlatformAdminToken = relayNodesAdminToken
		d.ManagementAPIEnabled = true
		d.ManagementTokenRatePerSecond = 1000
		d.ManagementTokenBurst = 1000
		d.Mailer = &mailer.Recorder{}
		d.MailFrom = "no-reply@example.test"
		d.EmailVerifySigningKey = []byte(testEmailVerifySigningKey)
		d.ControlPanel.FleetEnabled = true
		d.ControlPanel.BaseURL = "https://app.example.test"
		d.Fleet, w.conns = isolationFleet(t, d)
	})
	w.url = srv.URL
	return w
}

// side makes a project with an API key and a management token that have every
// scope. tenantID 0 makes a new tenant.
func (w *isolationWorld) side(authz *rbac.Authorizer, name string, tenantID int64) isolationSide {
	w.t.Helper()
	s := isolationSide{key: name, mgmt: "ggm_" + name, tenantID: tenantID}
	if tenantID == 0 {
		s.tenantID, s.projectID = seedTenantWithAPIKey(w.t, w.c.bootstrapPool, 0, name)
		for _, feature := range []string{"dedicated_servers", "fleet_plugin_backend", "fleet_connections", "p2p_relay"} {
			w.exec(`INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES ($1, $2, true)`, s.tenantID, feature)
		}
	} else {
		s.projectID = w.scalar(`INSERT INTO projects (tenant_id, name) VALUES ($1, $2) RETURNING id`, tenantID, name)
		sum := sha256.Sum256([]byte(name))
		w.exec(`INSERT INTO api_keys (tenant_id, project_id, key_hash, key_type) VALUES ($1, $2, $3, 'secret')`,
			tenantID, s.projectID, sum[:])
	}
	w.exec(`UPDATE api_keys SET scopes = ARRAY['matchmaker', 'fleet', 'p2p_relay'] WHERE project_id = $1`, s.projectID)

	user := w.scalar(`INSERT INTO control_panel_users (email, password_hash, email_verified_at)
		VALUES ($1, '\x00'::bytea, now()) RETURNING id`, name+"@example.test")
	require.NoError(w.t, authz.SetControlPanelMembershipRole(user, s.tenantID, "owner"))
	scopes := make([]string, 0, len(managementtoken.Scopes))
	for _, scope := range managementtoken.Scopes {
		scopes = append(scopes, scope.Scope)
	}
	sum := sha256.Sum256([]byte(s.mgmt))
	w.exec(`INSERT INTO management_tokens (tenant_id, project_id, created_by_user_id, label, token_hash, token_hint, scopes, expires_at)
		VALUES ($1, $2, $3, 'test', $4, 'hint', $5, now() + interval '1 hour')`,
		s.tenantID, s.projectID, user, sum[:], scopes)
	return s
}

func (w *isolationWorld) exec(sql string, args ...any) {
	w.t.Helper()
	_, err := w.c.bootstrapPool.Exec(context.Background(), sql, args...)
	require.NoError(w.t, err)
}

func (w *isolationWorld) scalar(sql string, args ...any) int64 {
	w.t.Helper()
	var n int64
	require.NoError(w.t, w.c.bootstrapPool.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func (w *isolationWorld) account(p isolationPlayer) string {
	w.t.Helper()
	var id string
	require.NoError(w.t, w.c.bootstrapPool.QueryRow(context.Background(),
		`SELECT player_account_id::text FROM project_players WHERE id = $1`, p.id).Scan(&id))
	return id
}

// player signs in a new player that has a linked player account, because the
// friend routes refuse a player with no account before they read the id.
func (w *isolationWorld) player(s isolationSide) isolationPlayer {
	w.t.Helper()
	token, id := anonymousLoginWithID(w.t, w.url, s.key)
	linkPlayerAccount(w.t, w.c, id)
	return isolationPlayer{token: token, id: id}
}

func (w *isolationWorld) send(method, path, bearer, session string, body any, header map[string]string) (int, string) {
	w.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(w.t, err)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, w.url+path, reader)
	require.NoError(w.t, err)
	req.Header.Set("Authorization", "Bearer "+bearer)
	if session != "" {
		req.Header.Set("X-Session-Token", session)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range header {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(w.t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(w.t, err)
	return resp.StatusCode, string(raw)
}

// as sends a request that prepares a case. It must succeed.
func (w *isolationWorld) as(p isolationPlayer, method, path string, body, out any) {
	w.t.Helper()
	status, raw := w.send(method, path, w.owner.key, p.token, body, map[string]string{"Idempotency-Key": "setup"})
	require.Less(w.t, status, 300, "%s %s: %s", method, path, raw)
	if out != nil {
		require.NoError(w.t, json.Unmarshal([]byte(raw), out))
	}
}

// snapshot is a hash of each table, or of the rows of one project when
// projectID is not 0. It leaves out last_used_at, which a caller changes on
// its own token.
func (w *isolationWorld) snapshot(projectID int64) map[string]string {
	w.t.Helper()
	ctx := context.Background()
	rows, err := w.c.bootstrapPool.Query(ctx, `
		SELECT t.table_name, EXISTS (SELECT 1 FROM information_schema.columns c
			WHERE c.table_schema = 'public' AND c.table_name = t.table_name AND c.column_name = 'project_id')
		FROM information_schema.tables t
		WHERE t.table_schema = 'public' AND t.table_type = 'BASE TABLE'`)
	require.NoError(w.t, err)
	var parts []string
	for rows.Next() {
		var table string
		var hasProject bool
		require.NoError(w.t, rows.Scan(&table, &hasProject))
		if projectID != 0 && !hasProject {
			continue
		}
		where := ""
		if projectID != 0 {
			where = fmt.Sprintf(" WHERE x.project_id = %d", projectID)
		}
		parts = append(parts, fmt.Sprintf(
			`SELECT '%s', coalesce(md5(string_agg(r, '|' ORDER BY r)), '')
			FROM (SELECT (to_jsonb(x) - 'last_used_at')::text AS r FROM public.%q x%s) rows`, table, table, where))
	}
	require.NoError(w.t, rows.Err())

	rows, err = w.c.bootstrapPool.Query(ctx, strings.Join(parts, " UNION ALL "))
	require.NoError(w.t, err)
	out := map[string]string{}
	for rows.Next() {
		var table, hash string
		require.NoError(w.t, rows.Scan(&table, &hash))
		out[table] = hash
	}
	require.NoError(w.t, rows.Err())
	return out
}

type isolationRoute struct {
	id, method, path string
	playerSession    bool
	managementToken  bool
}

// isolationRoutes lists the routes of the API that have a path parameter.
func isolationRoutes(t *testing.T) []isolationRoute {
	t.Helper()
	raw, err := json.Marshal(httpapi.OpenAPIDoc("test"))
	require.NoError(t, err)
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	var routes []isolationRoute
	for path, operations := range doc.Paths {
		if !strings.Contains(path, "{") {
			continue
		}
		for method, rawOperation := range operations {
			var operation struct {
				ID       string                `json:"operationId"`
				Security []map[string][]string `json:"security"`
			}
			require.NoError(t, json.Unmarshal(rawOperation, &operation))
			route := isolationRoute{id: operation.ID, method: strings.ToUpper(method), path: path}
			for _, security := range operation.Security {
				_, player := security["PlayerSession"]
				_, management := security["ManagementToken"]
				route.playerSession = route.playerSession || player
				route.managementToken = route.managementToken || management
			}
			routes = append(routes, route)
		}
	}
	slices.SortFunc(routes, func(a, b isolationRoute) int { return strings.Compare(a.id, b.id) })
	return routes
}

var pathParameter = regexp.MustCompile(`\{[^}]+\}`)

func (r isolationRoute) url(t *testing.T, call isolationCall) string {
	t.Helper()
	require.Len(t, call.path, len(pathParameter.FindAllString(r.path, -1)), "one value for each path parameter")
	i := -1
	path := pathParameter.ReplaceAllStringFunc(r.path, func(string) string {
		i++
		return url.PathEscape(fmt.Sprint(call.path[i]))
	})
	return path + call.query
}

func TestRouteIsolation_every_route_with_an_id_should_have_a_case(t *testing.T) {
	var routes []string
	for _, route := range isolationRoutes(t) {
		routes = append(routes, route.id)
	}
	cases := make([]string, 0, len(isolationCases))
	for id := range isolationCases {
		cases = append(cases, id)
	}

	assert.ElementsMatch(t, routes, cases)
}

func TestRouteIsolation_should_refuse_an_id_of_another_project_or_tenant(t *testing.T) {
	w := newIsolationWorld(t)
	attackers := []struct {
		name string
		side isolationSide
	}{{"another_project", w.sibling}, {"another_tenant", w.foreign}}

	for _, route := range isolationRoutes(t) {
		prepare, ok := isolationCases[route.id]
		if !ok {
			continue
		}
		t.Run(route.id, func(t *testing.T) {
			w.t = t
			call := prepare(w)
			target := route.url(t, call)
			for _, attacker := range attackers {
				t.Run(attacker.name, func(t *testing.T) {
					bearer, session := attacker.side.key, ""
					if route.managementToken {
						bearer = attacker.side.mgmt
					}
					if route.playerSession {
						session = w.player(attacker.side).token
					}
					var scope int64
					if call.ownName {
						scope = w.owner.projectID
					}
					before := w.snapshot(scope)

					status, body := w.send(route.method, target, bearer, session, call.body, call.header)

					if !call.ownName {
						assert.Equal(t, cmp.Or(call.refusal, http.StatusNotFound), status, body)
					}
					if call.secret != "" {
						assert.NotContains(t, body, call.secret)
					}
					assert.Empty(t, changedTables(before, w.snapshot(scope)), "the request of the attacker changed these tables")
				})
			}

			bearer := w.owner.key
			if route.managementToken {
				bearer = w.owner.mgmt
			}
			if call.bearer != "" {
				bearer = call.bearer
			}
			status, body := w.send(route.method, target, bearer, call.player.token, call.body, call.header)

			assert.Less(t, status, 300, "the request of the owner must work, or the case proves nothing: %s", body)
			if call.secret != "" && route.method == http.MethodGet {
				assert.Contains(t, body, call.secret, "the owner must see the value that the attackers must not see")
			}
		})
	}
}

// ---- helpers that make the resources of the owner ----

func (w *isolationWorld) board() int64 {
	w.t.Helper()
	return w.scalar(`INSERT INTO leaderboards (tenant_id, project_id, name, client_submissions)
		VALUES ($1, $2, 'owner-board-' || gen_random_uuid(), true) RETURNING id`, w.owner.tenantID, w.owner.projectID)
}

// scoredBoard has one entry of the returned player.
func (w *isolationWorld) scoredBoard() (int64, isolationPlayer) {
	w.t.Helper()
	board, p := w.board(), w.player(w.owner)
	w.as(p, http.MethodPost, fmt.Sprintf("/v1/leaderboards/%d/scores", board), map[string]any{"score": 424242}, nil)
	return board, p
}

func (w *isolationWorld) periodBoard() int64 {
	w.t.Helper()
	board := w.board()
	w.exec(`UPDATE leaderboards SET reset_schedule = 'daily', current_period = 2, period_started_at = now(),
		next_reset_at = now() + interval '1 day' WHERE id = $1`, board)
	w.exec(`INSERT INTO leaderboard_periods (tenant_id, leaderboard_id, period, started_at, ended_at)
		VALUES ($1, $2, 1, '2001-02-03', '2001-02-04')`, w.owner.tenantID, board)
	return board
}

func (w *isolationWorld) friends() (a, b isolationPlayer) {
	w.t.Helper()
	a, b = w.player(w.owner), w.player(w.owner)
	makeFriends(w.t, w.c, w.url, w.owner.key, a.id, a.token, b.id, b.token)
	return a, b
}

// session is an open game session with the host and one guest.
func (w *isolationWorld) session() (id string, host, guest isolationPlayer) {
	w.t.Helper()
	host, guest = w.player(w.owner), w.player(w.owner)
	id = createSession(w.t, w.url, w.owner.key, host.token, 4).SessionID
	w.as(guest, http.MethodPost, "/v1/game-session/"+id+"/join", map[string]any{"public_addr": addr("5.6.7.8", 9001)}, nil)
	return id, host, guest
}

func isolationTicket() map[string]any {
	return map[string]any{"mode": "match_only", "min_count": 2, "max_count": 2}
}

func (w *isolationWorld) ticket() (int64, isolationPlayer) {
	w.t.Helper()
	p := w.player(w.owner)
	var out struct {
		ID int64 `json:"id"`
	}
	// A mode that no other ticket has, so the worker cannot match it.
	body := isolationTicket()
	body["game_mode"] = fmt.Sprintf("solo-%d", p.id)
	w.as(p, http.MethodPost, "/v1/matchmaker/tickets", body, &out)
	return out.ID, p
}

func (w *isolationWorld) party() (party.Party, isolationPlayer) {
	w.t.Helper()
	leader := w.player(w.owner)
	var p party.Party
	settings := isolationTicket()
	settings["game_mode"] = fmt.Sprintf("party-%d", leader.id)
	w.as(leader, http.MethodPost, "/v1/parties", map[string]any{"settings": settings}, &p)
	return p, leader
}

func partyPath(p party.Party, suffix string) string {
	return fmt.Sprintf("/v1/parties/%d%s", p.ID, suffix)
}

// fullParty has a leader and one member.
func (w *isolationWorld) fullParty() (p party.Party, leader, member isolationPlayer) {
	w.t.Helper()
	p, leader = w.party()
	member = w.player(w.owner)
	var code party.Code
	w.as(leader, http.MethodPost, partyPath(p, "/invite-codes"), map[string]any{"expected_version": p.Version, "max_uses": 1}, &code)
	w.as(member, http.MethodPost, "/v1/parties/join", map[string]any{"code": code.Code}, &p)
	return p, leader, member
}

func (w *isolationWorld) ready(p *party.Party, members ...isolationPlayer) {
	w.t.Helper()
	for _, m := range members {
		w.as(m, http.MethodPut, partyPath(*p, "/members/me/ready"),
			map[string]any{"expected_version": p.Version, "ready": true, "properties": map[string]any{}}, p)
	}
}

func (w *isolationWorld) queuedParty() (p party.Party, leader, member isolationPlayer) {
	w.t.Helper()
	p, leader, member = w.fullParty()
	w.ready(&p, leader, member)
	w.as(leader, http.MethodPost, partyPath(p, "/queue"), map[string]any{"expected_version": p.Version}, &p)
	return p, leader, member
}

func (w *isolationWorld) partyInvite() (party.Invite, isolationPlayer) {
	w.t.Helper()
	leader, friend := w.friends()
	var p party.Party
	w.as(leader, http.MethodPost, "/v1/parties", map[string]any{"settings": isolationTicket()}, &p)
	var invite party.Invite
	w.as(leader, http.MethodPost, partyPath(p, "/invites"),
		map[string]any{"expected_version": p.Version, "player_id": friend.id}, &invite)
	return invite, friend
}

func (w *isolationWorld) savedObject() isolationPlayer {
	w.t.Helper()
	p := w.player(w.owner)
	w.as(p, http.MethodPut, "/v1/storage/objects/save", map[string]any{"note": "owner-save"}, nil)
	return p
}

func (w *isolationWorld) playerWithAddress() isolationPlayer {
	w.t.Helper()
	p := w.player(w.owner)
	w.as(p, http.MethodPut, "/v1/account/remote-addrs",
		remoteAddrsBody{Addresses: []remoteAddrEntry{{Type: "ip", Address: "203.0.113.77:9000"}}}, nil)
	return p
}

func (w *isolationWorld) apiKey() int64 {
	w.t.Helper()
	status, raw := w.send(http.MethodPost, "/v1/project/api-keys", w.owner.mgmt, "", map[string]any{"label": "owner-key"}, nil)
	require.Equal(w.t, http.StatusOK, status, raw)
	var out struct {
		ID int64 `json:"api_key_id"`
	}
	require.NoError(w.t, json.Unmarshal([]byte(raw), &out))
	return out.ID
}

func (w *isolationWorld) fleet() int64 {
	w.t.Helper()
	return w.scalar(`INSERT INTO fleets (tenant_id, project_id, name, backend, config)
		VALUES ($1, $2, 'owner-fleet-' || gen_random_uuid(), 'plugin:agones', '{"fleet_name":"gs"}') RETURNING id`,
		w.owner.tenantID, w.owner.projectID)
}

// connection is a fleet connection of the owner. Its name is in no answer
// of the health or test route, so the cases check the status and the tables.
func (w *isolationWorld) connection() int64 {
	w.t.Helper()
	c, err := w.conns.Create(context.Background(), w.owner.tenantID, fleet.ConnectionCreate{
		ProjectID: w.owner.projectID, Name: fmt.Sprintf("owner-connection-%d", time.Now().UnixNano()), Plugin: "fakeconn",
		Secrets: fleet.Secrets{"token": "owner-connection-token"},
	})
	require.NoError(w.t, err)
	return c.ID
}

func (w *isolationWorld) allocation() int64 {
	w.t.Helper()
	id := w.scalar(`INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, region, address, status)
		VALUES ($1, $2, $3, 'plugin:agones', 'gs-1', 'owner-region', '203.0.113.5:7777', 'ready') RETURNING id`,
		w.owner.tenantID, w.owner.projectID, w.fleet())
	w.exec(`INSERT INTO fleet_allocation_events (tenant_id, allocation_id, status) VALUES ($1, $2, 'ready')`, w.owner.tenantID, id)
	return id
}

// managedBoard was made and changed through the management API, so it has two
// revisions.
func (w *isolationWorld) managedBoard() (id, first, second int64) {
	w.t.Helper()
	var out struct {
		ID       int64 `json:"leaderboard_id"`
		Revision int64 `json:"revision"`
	}
	name := fmt.Sprintf("owner-managed-%d", time.Now().UnixNano())
	status, raw := w.send(http.MethodPost, "/v1/project/leaderboards", w.owner.mgmt, "", map[string]any{"name": name}, nil)
	require.Equal(w.t, http.StatusOK, status, raw)
	require.NoError(w.t, json.Unmarshal([]byte(raw), &out))
	id, first = out.ID, out.Revision
	status, raw = w.send(http.MethodPut, fmt.Sprintf("/v1/project/leaderboards/%d", id), w.owner.mgmt, "",
		map[string]any{"name": name + "-b", "expected_revision": first}, nil)
	require.Equal(w.t, http.StatusOK, status, raw)
	require.NoError(w.t, json.Unmarshal([]byte(raw), &out))
	return id, first, out.Revision
}

func (w *isolationWorld) relayNode() int64 {
	w.t.Helper()
	return w.scalar(`INSERT INTO relay_nodes (region, turn_urls, lifecycle_url)
		VALUES ('us-east', ARRAY['turn:relay.example.com:3478'], 'http://10.0.0.5:9091/' || gen_random_uuid()) RETURNING id`)
}

// matchedParty has played a match, and all its members are ready again.
func (w *isolationWorld) matchedParty() (party.Party, isolationPlayer) {
	w.t.Helper()
	p, leader, member := w.queuedParty()
	require.NoError(w.t, w.worker.Tick(context.Background()))
	w.as(leader, http.MethodGet, "/v1/parties/current", nil, &p)
	require.Equal(w.t, "matched", p.State)
	w.ready(&p, leader, member)
	return p, leader
}

// requestByAccount names the sender of an open friend request by account.
func (w *isolationWorld) requestByAccount() isolationCall {
	from, to := w.player(w.owner), w.player(w.owner)
	w.as(from, http.MethodPost, fmt.Sprintf("/v1/friends/%d/request", to.id), nil, nil)
	return isolationCall{path: []any{w.account(from)}, player: to}
}

// changedTables names the tables that are different in two snapshots.
func changedTables(before, after map[string]string) []string {
	var changed []string
	for table, hash := range after {
		if before[table] != hash {
			changed = append(changed, table)
		}
	}
	return changed
}

func version(p party.Party) map[string]any { return map[string]any{"expected_version": p.Version} }

var isolationCases = map[string]isolationCase{
	// Relay nodes belong to the platform, so no tenant key can change one.
	"setRelayNodeWeight": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.relayNode()}, body: map[string]any{"weight": 0}, bearer: relayNodesAdminToken, refusal: http.StatusUnauthorized}
	},
	"retireRelayNode": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.relayNode()}, bearer: relayNodesAdminToken, refusal: http.StatusUnauthorized}
	},

	"fleetServersList": func(w *isolationWorld) isolationCall {
		p := w.player(w.owner)
		w.as(p, http.MethodPost, "/v1/fleets/heartbeat",
			map[string]any{"agones_name": "gs-1", "fleet": "arena", "name": "owner-server", "address": "203.0.113.9:7777", "max_players": 8}, nil)
		return isolationCall{path: []any{"arena"}, player: p, secret: "owner-server", ownName: true}
	},

	"requestFriend": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.player(w.owner).id}, player: w.player(w.owner)}
	},
	"acceptFriend": func(w *isolationWorld) isolationCall {
		from, to := w.player(w.owner), w.player(w.owner)
		w.as(from, http.MethodPost, fmt.Sprintf("/v1/friends/%d/request", to.id), nil, nil)
		return isolationCall{path: []any{from.id}, player: to}
	},
	"rejectFriend": func(w *isolationWorld) isolationCall {
		from, to := w.player(w.owner), w.player(w.owner)
		w.as(from, http.MethodPost, fmt.Sprintf("/v1/friends/%d/request", to.id), nil, nil)
		return isolationCall{path: []any{from.id}, player: to}
	},
	"blockFriend": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.player(w.owner).id}, player: w.player(w.owner)}
	},
	"unblockFriend": func(w *isolationWorld) isolationCall {
		p, blocked := w.player(w.owner), w.player(w.owner)
		w.as(p, http.MethodPost, fmt.Sprintf("/v1/friends/%d/block", blocked.id), nil, nil)
		return isolationCall{path: []any{blocked.id}, player: p}
	},
	"deleteFriend": func(w *isolationWorld) isolationCall {
		a, b := w.friends()
		return isolationCall{path: []any{b.id}, player: a}
	},
	"deleteFriendByAccount": func(w *isolationWorld) isolationCall {
		a, b := w.friends()
		return isolationCall{path: []any{w.account(b)}, player: a}
	},
	"unblockFriendByAccount": func(w *isolationWorld) isolationCall {
		p, blocked := w.player(w.owner), w.player(w.owner)
		w.as(p, http.MethodPost, fmt.Sprintf("/v1/friends/%d/block", blocked.id), nil, nil)
		return isolationCall{path: []any{w.account(blocked)}, player: p}
	},
	"acceptFriendByAccount": (*isolationWorld).requestByAccount,
	"rejectFriendByAccount": (*isolationWorld).requestByAccount,
	"blockFriendByAccount":  (*isolationWorld).requestByAccount,
	"getFriendRemoteAddrs": func(w *isolationWorld) isolationCall {
		a, b := w.playerWithAddress(), w.player(w.owner)
		makeFriends(w.t, w.c, w.url, w.owner.key, a.id, a.token, b.id, b.token)
		return isolationCall{path: []any{a.id}, player: b, secret: "203.0.113.77"}
	},

	"getGameSession": func(w *isolationWorld) isolationCall {
		id, host, _ := w.session()
		return isolationCall{path: []any{id}, player: host, secret: "5.6.7.8"}
	},
	"leaveGameSession": func(w *isolationWorld) isolationCall {
		id, _, guest := w.session()
		return isolationCall{path: []any{id}, player: guest}
	},
	"heartbeatGameSession": func(w *isolationWorld) isolationCall {
		id, _, guest := w.session()
		return isolationCall{path: []any{id}, body: map[string]any{}, player: guest, secret: "1.2.3.4"}
	},
	"joinGameSession": func(w *isolationWorld) isolationCall {
		id, _, _ := w.session()
		return isolationCall{path: []any{id}, body: map[string]any{"public_addr": addr("9.9.9.9", 9002)}, player: w.player(w.owner), secret: "1.2.3.4"}
	},
	"pollGameSessionSignals": func(w *isolationWorld) isolationCall {
		id, host, guest := w.session()
		w.as(host, http.MethodPost, "/v1/game-session/"+id+"/signals", isolationSignal(guest), nil)
		return isolationCall{path: []any{id}, player: guest, secret: "owner-payload"}
	},
	"sendGameSessionSignal": func(w *isolationWorld) isolationCall {
		id, host, guest := w.session()
		return isolationCall{path: []any{id}, body: isolationSignal(guest), player: host}
	},
	"deleteGameInvite": func(w *isolationWorld) isolationCall {
		id, host, _ := w.session()
		invite := w.scalar(`INSERT INTO game_invite (tenant_id, project_id, from_player_id, to_player_id, session_id, join_code, expires_at)
			SELECT tenant_id, project_id, $2, $3, id, join_code, now() + interval '5 minutes' FROM game_session WHERE id = $1 RETURNING id`,
			id, host.id, w.player(w.owner).id)
		return isolationCall{path: []any{invite}, player: host}
	},

	"leaderboardTop": func(w *isolationWorld) isolationCall {
		board, p := w.scoredBoard()
		return isolationCall{path: []any{board}, player: p, secret: "424242"}
	},
	"leaderboardAroundMe": func(w *isolationWorld) isolationCall {
		board, p := w.scoredBoard()
		return isolationCall{path: []any{board}, player: p, secret: "424242"}
	},
	"leaderboardFriends": func(w *isolationWorld) isolationCall {
		board, p := w.scoredBoard()
		return isolationCall{path: []any{board}, player: p, secret: "424242"}
	},
	"listLeaderboardPeriods": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.periodBoard()}, player: w.player(w.owner), secret: "2001-02-03"}
	},
	"leaderboardPeriodTop": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.periodBoard(), 1}, player: w.player(w.owner)}
	},
	"submitScore": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.board()}, body: map[string]any{"score": 1}, player: w.player(w.owner)}
	},
	"serverSubmitScore": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.board()}, body: map[string]any{"score": 1, "player_id": w.player(w.owner).id}}
	},

	"getMatchmakerTicket": func(w *isolationWorld) isolationCall {
		id, p := w.ticket()
		return isolationCall{path: []any{id}, player: p, secret: fmt.Sprintf("solo-%d", p.id)}
	},
	"cancelMatchmakerTicket": func(w *isolationWorld) isolationCall {
		id, p := w.ticket()
		return isolationCall{path: []any{id}, player: p}
	},

	"getParty": func(w *isolationWorld) isolationCall {
		p, leader := w.party()
		return isolationCall{path: []any{p.ID}, player: leader, secret: p.Settings.GameMode}
	},
	"disbandParty": func(w *isolationWorld) isolationCall {
		p, leader := w.party()
		return isolationCall{path: []any{p.ID}, body: version(p), player: leader, secret: p.Settings.GameMode}
	},
	"updateParty": func(w *isolationWorld) isolationCall {
		p, leader := w.party()
		body := version(p)
		body["settings"] = isolationTicket()
		return isolationCall{path: []any{p.ID}, body: body, player: leader}
	},
	"heartbeatParty": func(w *isolationWorld) isolationCall {
		p, leader := w.party()
		return isolationCall{path: []any{p.ID}, body: version(p), player: leader, secret: p.Settings.GameMode}
	},
	"createPartyCode": func(w *isolationWorld) isolationCall {
		p, leader := w.party()
		body := version(p)
		body["max_uses"] = 1
		return isolationCall{path: []any{p.ID}, body: body, player: leader}
	},
	"revokePartyCode": func(w *isolationWorld) isolationCall {
		p, leader := w.party()
		body := version(p)
		body["max_uses"] = 1
		var code party.Code
		w.as(leader, http.MethodPost, partyPath(p, "/invite-codes"), body, &code)
		return isolationCall{path: []any{p.ID, code.ID}, body: map[string]any{"expected_version": code.PartyVersion}, player: leader}
	},
	"invitePartyFriend": func(w *isolationWorld) isolationCall {
		leader, friend := w.friends()
		var p party.Party
		w.as(leader, http.MethodPost, "/v1/parties", map[string]any{"settings": isolationTicket()}, &p)
		body := version(p)
		body["player_id"] = friend.id
		return isolationCall{path: []any{p.ID}, body: body, player: leader}
	},
	"leaveParty": func(w *isolationWorld) isolationCall {
		p, _, member := w.fullParty()
		return isolationCall{path: []any{p.ID}, body: version(p), player: member}
	},
	"readyPartyMember": func(w *isolationWorld) isolationCall {
		p, leader := w.party()
		body := version(p)
		body["ready"], body["properties"] = true, map[string]any{}
		return isolationCall{path: []any{p.ID}, body: body, player: leader}
	},
	"kickPartyMember": func(w *isolationWorld) isolationCall {
		p, leader, member := w.fullParty()
		return isolationCall{path: []any{p.ID, member.id}, body: version(p), player: leader}
	},
	"queueParty": func(w *isolationWorld) isolationCall {
		p, leader, member := w.fullParty()
		w.ready(&p, leader, member)
		return isolationCall{path: []any{p.ID}, body: version(p), header: map[string]string{"Idempotency-Key": "queue"}, player: leader}
	},
	"cancelPartyQueue": func(w *isolationWorld) isolationCall {
		p, leader, _ := w.queuedParty()
		return isolationCall{path: []any{p.ID}, body: version(p), player: leader}
	},
	"rematchParty": func(w *isolationWorld) isolationCall {
		p, leader := w.matchedParty()
		body := version(p)
		body["last_match_id"] = p.LastMatchID
		return isolationCall{path: []any{p.ID}, body: body, header: map[string]string{"Idempotency-Key": "rematch"}, player: leader}
	},
	"acceptPartyInvite": func(w *isolationWorld) isolationCall {
		invite, friend := w.partyInvite()
		return isolationCall{path: []any{invite.ID}, body: map[string]any{"expected_version": invite.PartyVersion}, player: friend}
	},
	"declinePartyInvite": func(w *isolationWorld) isolationCall {
		invite, friend := w.partyInvite()
		return isolationCall{path: []any{invite.ID}, body: map[string]any{"expected_version": invite.PartyVersion}, player: friend}
	},

	"getPlayer": func(w *isolationWorld) isolationCall {
		p := w.player(w.owner)
		return isolationCall{path: []any{p.id}, player: p}
	},
	"resolveFriendCode": func(w *isolationWorld) isolationCall {
		target := w.player(w.owner)
		w.exec(`UPDATE project_players SET friend_code = 'XKCD4242' WHERE id = $1`, target.id)
		return isolationCall{path: []any{"XKCD4242"}, player: w.player(w.owner)}
	},

	"getStorageObject": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{"save"}, player: w.savedObject(), secret: "owner-save", ownName: true}
	},
	"putStorageObject": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{"save"}, body: map[string]any{"note": "new"}, player: w.savedObject(), secret: "owner-save", ownName: true}
	},
	"deleteStorageObject": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{"save"}, player: w.savedObject(), secret: "owner-save", ownName: true}
	},
	"serverGetPlayerRemoteAddrs": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.playerWithAddress().id}, secret: "203.0.113.77"}
	},
	"serverListStorageObjects": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.savedObject().id}}
	},
	"serverGetStorageObject": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.savedObject().id, "save"}, secret: "owner-save"}
	},
	"serverPutStorageObject": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.savedObject().id, "save"}, body: map[string]any{"note": "new"}, secret: "owner-save"}
	},

	"getProjectAllocation": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.allocation()}, secret: "owner-region"}
	},
	"listProjectAllocationEvents": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.allocation()}, secret: "ready"}
	},
	"deallocateProjectServer": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.allocation()}, secret: "owner-region"}
	},
	"updateProjectAPIKeyFeatures": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.apiKey()}, body: map[string]any{"scopes": []string{}}}
	},
	"updateProjectAPIKeyLabel": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.apiKey()}, body: map[string]any{"label": "new"}}
	},
	"revokeProjectAPIKey": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.apiKey()}}
	},
	"getProjectFleet": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.fleet()}, secret: "owner-fleet"}
	},
	"updateProjectFleet": func(w *isolationWorld) isolationCall {
		id := w.fleet()
		return isolationCall{path: []any{id}, body: map[string]any{"name": fmt.Sprintf("new-%d", id)}}
	},
	"deleteProjectFleet": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.fleet()}}
	},
	"restoreProjectFleet": func(w *isolationWorld) isolationCall {
		id := w.fleet()
		w.exec(`UPDATE fleets SET deleted_at = now() WHERE id = $1`, id)
		return isolationCall{path: []any{id}, secret: "owner-fleet"}
	},
	// The owner never sees the token either, so the GET case sets no secret.
	"getProjectFleetConnectionHealth": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.connection()}}
	},
	"testProjectFleetConnection": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.connection()}, secret: "owner-connection-token"}
	},
	"getProjectLeaderboard": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.board()}, secret: "owner-board"}
	},
	"updateProjectLeaderboard": func(w *isolationWorld) isolationCall {
		id, _, revision := w.managedBoard()
		return isolationCall{path: []any{id}, body: map[string]any{"name": fmt.Sprintf("new-%d", id), "expected_revision": revision}}
	},
	"deleteProjectLeaderboard": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.board()}}
	},
	"restoreProjectLeaderboard": func(w *isolationWorld) isolationCall {
		id := w.board()
		w.exec(`UPDATE leaderboards SET deleted_at = now() WHERE id = $1`, id)
		return isolationCall{path: []any{id}, secret: "owner-board"}
	},
	"rollbackProjectLeaderboard": func(w *isolationWorld) isolationCall {
		id, first, second := w.managedBoard()
		return isolationCall{path: []any{id}, body: map[string]any{"revision": first, "expected_revision": second}}
	},
	"getProjectPlayer": func(w *isolationWorld) isolationCall {
		p := w.player(w.owner)
		w.exec(`UPDATE project_players SET email = 'owner-player@example.test' WHERE id = $1`, p.id)
		return isolationCall{path: []any{p.id}, secret: "owner-player@example.test"}
	},
	"setProjectPlayerDisabled": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.player(w.owner).id}, body: map[string]any{"disabled": true}}
	},
	"requestProjectPlayerDelete": func(w *isolationWorld) isolationCall {
		return isolationCall{path: []any{w.player(w.owner).id}}
	},
	"cancelProjectPlayerDelete": func(w *isolationWorld) isolationCall {
		p := w.player(w.owner)
		w.exec(`UPDATE project_players SET delete_requested_at = now() WHERE id = $1`, p.id)
		return isolationCall{path: []any{p.id}}
	},
	"linkProjectPlayer": func(w *isolationWorld) isolationCall {
		_, id := anonymousLoginWithID(w.t, w.url, w.owner.key)
		return isolationCall{path: []any{id}, body: map[string]any{"email": fmt.Sprintf("link-%d@example.test", id)}}
	},
}

func isolationSignal(to isolationPlayer) map[string]any {
	return map[string]any{"to_player_id": to.id, "negotiation_id": "neg-1", "kind": "offer", "payload": "owner-payload"}
}
