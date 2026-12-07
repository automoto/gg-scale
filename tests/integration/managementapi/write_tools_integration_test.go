//go:build integration

package managementapi_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func isError(res map[string]any) bool {
	v, _ := res["isError"].(bool)
	return v
}

func structured(res map[string]any) map[string]any {
	m, _ := res["structuredContent"].(map[string]any)
	return m
}

// writeToolCalls returns one valid call for each write tool. Each call is
// built fresh, so a test can run every call once.
func (f *fixture) writeToolCalls() map[string]struct {
	scope string
	args  map[string]any
} {
	board := f.board(f.projectA, "b"+strconv.FormatInt(time.Now().UnixNano(), 36))
	deleted := f.board(f.projectA, "d"+strconv.FormatInt(time.Now().UnixNano(), 36))
	f.exec(`UPDATE leaderboards SET deleted_at = now() WHERE id = $1`, deleted)
	key := f.key(f.tenantA, f.projectA, "publishable", "k"+strconv.FormatInt(time.Now().UnixNano(), 36))
	// revoke has its own key, so it never makes the other key calls answer
	// 404. A list that runs every call must run revoke before
	// create_secret_api_key, so the project stays under the fixture key limit.
	revoked := f.key(f.tenantA, f.projectA, "publishable", "r"+strconv.FormatInt(time.Now().UnixNano(), 36))
	return map[string]struct {
		scope string
		args  map[string]any
	}{
		"set_remote_config":       {"config:write", map[string]any{"config": map[string]any{"a": 1}, "expected_revision": 0}},
		"rollback_remote_config":  {"config:write", map[string]any{"revision": 1, "expected_revision": 0}},
		"create_leaderboard":      {"leaderboards:write", map[string]any{"name": "new-" + strconv.FormatInt(board, 10)}},
		"update_leaderboard":      {"leaderboards:write", map[string]any{"leaderboard_id": board, "expected_revision": 0, "name": "renamed"}},
		"rollback_leaderboard":    {"leaderboards:write", map[string]any{"leaderboard_id": board, "revision": 1, "expected_revision": 0}},
		"delete_leaderboard":      {"leaderboards:write", map[string]any{"leaderboard_id": board}},
		"restore_leaderboard":     {"leaderboards:write", map[string]any{"leaderboard_id": deleted}},
		"create_api_key":          {"keys:create", map[string]any{"label": "web build"}},
		"update_api_key_label":    {"keys:write", map[string]any{"api_key_id": key, "label": "renamed"}},
		"update_api_key_features": {"keys:write", map[string]any{"api_key_id": key, "scopes": []string{"matchmaker"}}},
		"set_allowed_origins":     {"origins:write", map[string]any{"origins": []string{"http://localhost:5173"}}},
		"revoke_api_key":          {"keys:revoke", map[string]any{"api_key_id": revoked}},
		"create_secret_api_key":   {"keys:secret", map[string]any{"label": "ci"}},
		"set_steam_auth":          {"steam:write", map[string]any{"app_id": "480", "web_api_key": "0123456789abcdef0123456789abcdef"}},
		"clear_steam_auth":        {"steam:write", map[string]any{}},
	}
}

// A write tool outside the token's scopes is hidden, so a call to it
// answers as an unknown tool.
func TestWriteTools_should_be_refused_without_their_scope(t *testing.T) {
	f := newFixture(t)
	tok := f.scopedToken()

	for name, c := range f.writeToolCalls() {
		t.Run(name, func(t *testing.T) {
			msg := f.rpcError(tok, name, c.args)

			assert.Equal(t, "unknown tool: "+name, msg)
		})
	}
}

func TestWriteTools_should_succeed_with_their_scope(t *testing.T) {
	f := newFixture(t)
	calls := f.writeToolCalls()

	for _, name := range []string{"set_remote_config", "create_leaderboard", "update_leaderboard",
		"delete_leaderboard", "restore_leaderboard", "create_api_key", "update_api_key_label", "update_api_key_features", "set_allowed_origins",
		"revoke_api_key", "create_secret_api_key"} {
		t.Run(name, func(t *testing.T) {
			c := calls[name]

			res := f.call(f.scopedToken(c.scope), name, c.args)

			assert.False(t, isError(res), resultText(res))
		})
	}
}

func TestWriteTools_should_be_refused_when_creator_lacks_the_pair(t *testing.T) {
	f := newFixture(t)
	admin := f.user("admin@example.com", f.tenantA, "admin")
	tok, _ := f.token(f.tenantA, f.projectA, admin, []string{"config:write"}, time.Hour)
	f.dropPair("role:tenant_admin", "project:*:config", "update")

	res := f.call(tok, "set_remote_config", map[string]any{"config": map[string]any{"a": 1}, "expected_revision": 0})

	assert.Contains(t, resultText(res), "does not have the update permission")
}

func TestWriteTools_set_remote_config_keeps_large_integers_exact(t *testing.T) {
	f := newFixture(t)

	f.call(f.scopedToken("config:write"), "set_remote_config",
		map[string]any{"config": json.RawMessage(`{"id":12345678901234567890}`), "expected_revision": 0})

	var config string
	require.NoError(t, f.owner.QueryRow(context.Background(),
		`SELECT remote_config::text FROM projects WHERE id = $1`, f.projectA).Scan(&config))
	assert.Contains(t, config, "12345678901234567890")
}

// An argument that is not in the tool schema is refused, as a direct HTTP
// request with key_type is (see tests/integration/projectapi).
func TestCreateAPIKey_should_not_make_a_secret_key(t *testing.T) {
	f := newFixture(t)

	msg := f.rpcError(f.scopedToken("keys:create"), "create_api_key", map[string]any{"label": "x", "key_type": "secret"})

	assert.Equal(t, []any{true, 0}, []any{strings.Contains(msg, "key_type"), f.count(`SELECT count(*) FROM api_keys`)}, msg)
}

func TestUpdateLeaderboard_should_refuse_an_unknown_argument_and_keep_the_board(t *testing.T) {
	f := newFixture(t)
	board := f.board(f.projectA, "keep")

	msg := f.rpcError(f.scopedToken("leaderboards:write"), "update_leaderboard",
		map[string]any{"leaderboard_id": board, "expected_revision": 0, "name": "renamed", "metadata_json": "{}"})

	assert.Equal(t, []any{true, 1}, []any{strings.Contains(msg, "metadata_json"),
		f.count(`SELECT count(*) FROM leaderboards WHERE id = $1 AND name = 'keep'`, board)}, msg)
}

func TestUpdateLeaderboard_should_accept_only_known_arguments(t *testing.T) {
	f := newFixture(t)
	board := f.board(f.projectA, "keep")

	res := f.call(f.scopedToken("leaderboards:write"), "update_leaderboard",
		map[string]any{"leaderboard_id": board, "expected_revision": 0, "name": "renamed", "metadata": map[string]any{"a": 1}})

	assert.False(t, isError(res), resultText(res))
}

// A hidden tool answers as unknown, also with an unknown argument, so a
// caller cannot probe for tools it was not offered.
func TestWriteTools_hidden_tool_with_an_unknown_argument_should_answer_unknown_tool(t *testing.T) {
	f := newFixture(t)

	msg := f.rpcError(f.scopedToken(), "create_api_key", map[string]any{"label": "x", "key_type": "secret"})

	assert.Equal(t, "unknown tool: create_api_key", msg)
}

func TestCreateAPIKey_should_refuse_scope_above_feature_grants(t *testing.T) {
	f := newFixture(t)

	res := f.call(f.scopedToken("keys:create"), "create_api_key", map[string]any{"label": "x", "scopes": []string{"p2p_relay"}})

	assert.Contains(t, resultText(res), "scope cannot be granted")
}

func TestWriteTools_should_not_find_leaderboards_of_other_projects(t *testing.T) {
	f := newFixture(t)
	tok := f.scopedToken("leaderboards:write")
	otherProject := f.board(f.projectB, "b")
	otherTenant := f.board(f.projectC, "c")
	deletedOther := f.board(f.projectB, "gone")
	f.exec(`UPDATE leaderboards SET deleted_at = now() WHERE id = $1`, deletedOther)

	cases := map[string]map[string]any{
		"update other project":   {"leaderboard_id": otherProject, "expected_revision": 0, "name": "x"},
		"update other tenant":    {"leaderboard_id": otherTenant, "expected_revision": 0, "name": "x"},
		"rollback other project": {"leaderboard_id": otherProject, "revision": 1, "expected_revision": 0},
		"delete other project":   {"leaderboard_id": otherProject},
		"delete other tenant":    {"leaderboard_id": otherTenant},
		"restore other project":  {"leaderboard_id": deletedOther},
	}
	tools := map[string]string{
		"update other project": "update_leaderboard", "update other tenant": "update_leaderboard",
		"rollback other project": "rollback_leaderboard", "delete other project": "delete_leaderboard",
		"delete other tenant": "delete_leaderboard", "restore other project": "restore_leaderboard",
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			res := f.call(tok, tools[name], args)

			assert.Equal(t, "not found in this Game Project", resultDetail(res))
		})
	}
	assert.Equal(t, 0, f.count(`SELECT count(*) FROM leaderboards WHERE id IN ($1, $2) AND (deleted_at IS NOT NULL OR name = 'x')`, otherProject, otherTenant))
}
