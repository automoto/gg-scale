//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/gamesession"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/tenant"
)

// ── helpers ─────────────────────────────────────────────────────────────────

func setPlayerEmail(t *testing.T, c *cluster, id int64, email string) {
	t.Helper()
	// bootstrapPool connects as the DB superuser, which bypasses RLS.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET email = $1, email_verified_at = now() WHERE id = $2`, email, id)
	require.NoError(t, err)
}

func makeFriends(t *testing.T, c *cluster, baseURL, apiKey string, idA int64, tokA string, idB int64, tokB string) {
	t.Helper()
	// Friends are account-scoped, so both project_players must be linked to a
	// global player_account before they can friend each other.
	linkPlayerAccount(t, c, idA)
	linkPlayerAccount(t, c, idB)
	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/friends/%d/request", baseURL, idB), apiKey, tokA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	resp, body = authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/friends/%d/accept", baseURL, idA), apiKey, tokB, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
}

// linkPlayerAccount creates a fresh verified player_account and links the
// given player to it (bootstrapPool bypasses RLS). Used by friend/game-invite
// tests since friends are account-scoped.
func linkPlayerAccount(t *testing.T, c *cluster, playerID int64) {
	t.Helper()
	// Idempotent: makeFriends may call this on an already-linked player.
	var existing *string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT player_account_id::text FROM project_players WHERE id = $1`, playerID).Scan(&existing))
	if existing != nil {
		return
	}
	var accID string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`INSERT INTO player_accounts (email, password_hash, email_verified_at)
		 VALUES ($1, '\x00'::bytea, now()) RETURNING id`,
		fmt.Sprintf("linked-%d@example.com", playerID)).Scan(&accID))
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET player_account_id = $1 WHERE id = $2`, accID, playerID)
	require.NoError(t, err)
}

func addr(ip string, port int) map[string]any {
	return map[string]any{"ip": ip, "port": port}
}

type sessionResp struct {
	SessionID string `json:"session_id"`
	JoinCode  string `json:"join_code"`
	State     string `json:"state"`
	Peers     []struct {
		PlayerID int64  `json:"player_id"`
		XUID     string `json:"xuid"`
	} `json:"peers"`
}

func createSession(t *testing.T, baseURL, apiKey, token string, maxPlayers int) sessionResp {
	t.Helper()
	resp, body := authedReq(t, http.MethodPost, baseURL+"/v1/game-session", apiKey, token,
		map[string]any{"public_addr": addr("1.2.3.4", 9000), "max_players": maxPlayers})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	var out sessionResp
	require.NoError(t, json.Unmarshal(body, &out))
	return out
}

// ── game session lifecycle ──────────────────────────────────────────────────

func TestGameSession_host_create_sees_self_as_peer(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, id := anonymousLoginWithID(t, srv.URL, "k")
	out := createSession(t, srv.URL, "k", tok, 2)

	assert.NotEmpty(t, out.SessionID)
	assert.Len(t, out.JoinCode, 6)
	assert.Equal(t, "open", out.State)
	require.Len(t, out.Peers, 1)
	assert.Equal(t, id, out.Peers[0].PlayerID)
}

func TestGameSession_negative_max_players_rejected(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
		map[string]any{"public_addr": addr("1.2.3.4", 9000), "max_players": -1})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
}

func TestGameSession_join_sees_both_peers(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokH, _ := anonymousLoginWithID(t, srv.URL, "k")
	tokJ, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tokH, 4)

	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/join", srv.URL, sess.SessionID), "k", tokJ,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var joined sessionResp
	require.NoError(t, json.Unmarshal(body, &joined))
	assert.Len(t, joined.Peers, 2)
}

func TestGameSession_resolve_by_join_code(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tok, 2)

	resp, body := authedReq(t, http.MethodGet,
		fmt.Sprintf("%s/v1/game-session?joinCode=%s", srv.URL, sess.JoinCode), "k", tok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var got struct {
		SessionID string `json:"session_id"`
	}
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, sess.SessionID, got.SessionID)
}

func TestGameSession_max_players_enforced(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokH, _ := anonymousLoginWithID(t, srv.URL, "k")
	tokJ, _ := anonymousLoginWithID(t, srv.URL, "k")
	tokK, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tokH, 2) // host + 1 joiner = full

	resp, _ := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/join", srv.URL, sess.SessionID), "k", tokJ,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/join", srv.URL, sess.SessionID), "k", tokK,
		map[string]any{"public_addr": addr("9.9.9.9", 9002)})
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
}

func TestGameSession_host_leave_ends_session(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokH, _ := anonymousLoginWithID(t, srv.URL, "k")
	tokJ, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tokH, 4)

	resp, _ := authedReq(t, http.MethodDelete,
		fmt.Sprintf("%s/v1/game-session/%s", srv.URL, sess.SessionID), "k", tokH, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/join", srv.URL, sess.SessionID), "k", tokJ,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	assert.Equal(t, http.StatusGone, resp.StatusCode, string(body))
}

func TestGameSession_heartbeat_non_member_rejected(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokH, _ := anonymousLoginWithID(t, srv.URL, "k")
	tokStranger, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tokH, 4)

	// Member heartbeat works.
	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/heartbeat", srv.URL, sess.SessionID), "k", tokH,
		map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	// Non-member with a valid session ID must not get the roster.
	resp, body = authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/heartbeat", srv.URL, sess.SessionID), "k", tokStranger,
		map[string]any{})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
}

func TestGameSession_expired_not_joinable(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	ctx := context.Background()
	var hostID int64
	require.NoError(t, c.bootstrapPool.QueryRow(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id) VALUES ($1,$2,'exp_host') RETURNING id`,
		tenantID, projectID).Scan(&hostID))
	_, err := c.bootstrapPool.Exec(ctx,
		`INSERT INTO game_session (id, join_code, tenant_id, project_id, host_player_id, state, props, max_players, expires_at)
		 VALUES ('gs_expired', 'EXP123', $1, $2, $3, 'open', '{}', 4, now() - interval '1 hour')`,
		tenantID, projectID, hostID)
	require.NoError(t, err)

	tokJ, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := authedReq(t, http.MethodPost,
		srv.URL+"/v1/game-session/gs_expired/join", "k", tokJ,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	assert.Equal(t, http.StatusGone, resp.StatusCode, string(body))
}

func TestGameSession_expired_session_not_open_on_get(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	ctx := context.Background()
	// The caller is the host so the member-only roster check admits them.
	tok, hostID := anonymousLoginWithID(t, srv.URL, "k")
	_, err := c.bootstrapPool.Exec(ctx,
		`INSERT INTO game_session (id, join_code, tenant_id, project_id, host_player_id, state, props, max_players, expires_at)
		 VALUES ('gs_getexp', 'GX1234', $1, $2, $3, 'open', '{}', 4, now() - interval '1 hour')`,
		tenantID, projectID, hostID)
	require.NoError(t, err)

	resp, body := authedReq(t, http.MethodGet,
		srv.URL+"/v1/game-session/gs_getexp", "k", tok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out struct {
		State     string    `json:"state"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	assert.Equal(t, "expired", out.State,
		"a session past expires_at must not read as open")
	assert.False(t, out.ExpiresAt.IsZero(), "GET must return expires_at")
}

func TestGameSession_get_returns_expires_at_for_live_session(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tok, 2)

	resp, body := authedReq(t, http.MethodGet,
		srv.URL+"/v1/game-session/"+sess.SessionID, "k", tok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out struct {
		State     string    `json:"state"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	assert.Equal(t, "open", out.State)
	assert.Greater(t, time.Until(out.ExpiresAt), 30*time.Minute,
		"a fresh session's expiry must be in the future")
}

func TestGameSession_join_keeps_plain_session_expiry(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	ctx := context.Background()
	tokJ, joinerID := anonymousLoginWithID(t, srv.URL, "k")
	_, err := c.bootstrapPool.Exec(ctx,
		`INSERT INTO game_session (id, join_code, tenant_id, project_id, host_player_id, state, props, max_players, expires_at)
		 VALUES ('gs_plain', 'PL1234', $1, $2, $3, 'open', '{}', 2, now() + interval '10 minutes')`,
		tenantID, projectID, joinerID)
	require.NoError(t, err)

	resp, body := authedReq(t, http.MethodPost,
		srv.URL+"/v1/game-session/gs_plain/join", "k", tokJ,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	var expires time.Time
	require.NoError(t, c.bootstrapPool.QueryRow(ctx,
		`SELECT expires_at FROM game_session WHERE id = 'gs_plain'`).Scan(&expires))
	assert.Less(t, time.Until(expires), time.Hour,
		"join must not extend a player-created session")
}

// seedSessionWithMember inserts one open session plus a peer row for the
// given player, expiring after ttl, so heartbeat tests control the remaining
// lifetime precisely.
func seedSessionWithMember(t *testing.T, c *cluster, tenantID, projectID, playerID int64, sessionID string, ttl time.Duration) {
	t.Helper()
	ctx := context.Background()
	_, err := c.bootstrapPool.Exec(ctx,
		`INSERT INTO game_session (id, join_code, tenant_id, project_id, host_player_id, state, props, max_players, expires_at)
		 VALUES ($1, $2, $3, $4, $5, 'open', '{}', 4, now() + $6::interval)`,
		sessionID, "J"+sessionID[len(sessionID)-5:], tenantID, projectID, playerID,
		fmt.Sprintf("%d seconds", int(ttl.Seconds())))
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(ctx,
		`INSERT INTO game_session_peer (tenant_id, session_id, player_id, ip, port)
		 VALUES ($1, $2, $3, '1.2.3.4', 9000)`,
		tenantID, sessionID, playerID)
	require.NoError(t, err)
}

func sessionExpiry(t *testing.T, c *cluster, sessionID string) time.Time {
	t.Helper()
	var expires time.Time
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT expires_at FROM game_session WHERE id = $1`, sessionID).Scan(&expires))
	return expires
}

func TestGameSession_heartbeat_extends_expiring_session(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, playerID := anonymousLoginWithID(t, srv.URL, "k")
	// 10 minutes left — under the 30-minute extension threshold.
	seedSessionWithMember(t, c, tenantID, projectID, playerID, "gs_hb_low", 10*time.Minute)

	resp, body := authedReq(t, http.MethodPost,
		srv.URL+"/v1/game-session/gs_hb_low/heartbeat", "k", tok, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	assert.Greater(t, time.Until(sessionExpiry(t, c, "gs_hb_low")), 50*time.Minute,
		"a member heartbeat under the threshold must slide the expiry out to the full window")
}

func TestGameSession_heartbeat_keeps_ample_expiry(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, playerID := anonymousLoginWithID(t, srv.URL, "k")
	// 45 minutes left — above the threshold, so the heartbeat must not write.
	seedSessionWithMember(t, c, tenantID, projectID, playerID, "gs_hb_high", 45*time.Minute)
	before := sessionExpiry(t, c, "gs_hb_high")

	resp, body := authedReq(t, http.MethodPost,
		srv.URL+"/v1/game-session/gs_hb_high/heartbeat", "k", tok, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	assert.Equal(t, before, sessionExpiry(t, c, "gs_hb_high"),
		"a heartbeat with ample lifetime left must not touch the expiry")
}

func TestGameSession_heartbeat_from_non_member_never_extends(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	_, memberID := anonymousLoginWithID(t, srv.URL, "k")
	tokOutsider, _ := anonymousLoginWithID(t, srv.URL, "k")
	seedSessionWithMember(t, c, tenantID, projectID, memberID, "gs_hb_out", 10*time.Minute)
	before := sessionExpiry(t, c, "gs_hb_out")

	resp, _ := authedReq(t, http.MethodPost,
		srv.URL+"/v1/game-session/gs_hb_out/heartbeat", "k", tokOutsider, map[string]any{})
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	assert.Equal(t, before, sessionExpiry(t, c, "gs_hb_out"),
		"a non-member heartbeat must not extend the session")
}

func TestGameSession_matchmade_lifecycle_join_heartbeat_hostend(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	ctx := context.Background()
	tok, playerID := anonymousLoginWithID(t, srv.URL, "k")
	// Matchmade pending session, host = the player, 10-minute pending TTL.
	// Private, as production matchmade sessions are; the host may still join.
	_, err := c.bootstrapPool.Exec(ctx,
		`INSERT INTO game_session (id, join_code, tenant_id, project_id, host_player_id, state, props, max_players, private, expires_at)
		 VALUES ('gs_life', 'LIFE01', $1, $2, $3, 'open', '{"matchmade": true}', 2, true, now() + interval '10 minutes')`,
		tenantID, projectID, playerID)
	require.NoError(t, err)

	// Join promotes past the pending TTL.
	resp, body := authedReq(t, http.MethodPost,
		srv.URL+"/v1/game-session/gs_life/join", "k", tok,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Greater(t, time.Until(sessionExpiry(t, c, "gs_life")), 45*time.Minute,
		"join must promote a matchmade session past its pending TTL")

	// Simulate most of the window elapsing, then a heartbeat sustains it.
	_, err = c.bootstrapPool.Exec(ctx,
		`UPDATE game_session SET expires_at = now() + interval '15 minutes' WHERE id = 'gs_life'`)
	require.NoError(t, err)
	resp, body = authedReq(t, http.MethodPost,
		srv.URL+"/v1/game-session/gs_life/heartbeat", "k", tok, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Greater(t, time.Until(sessionExpiry(t, c, "gs_life")), 50*time.Minute,
		"heartbeat must sustain an active session past the old expiry")

	// Host ends the match → the slot frees immediately.
	resp, _ = authedReq(t, http.MethodDelete,
		srv.URL+"/v1/game-session/gs_life", "k", tok, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	var state string
	require.NoError(t, c.bootstrapPool.QueryRow(ctx,
		`SELECT state FROM game_session WHERE id = 'gs_life'`).Scan(&state))
	assert.Equal(t, "ended", state)
}

// seedOpenSessions bulk-inserts n open sessions for the project so cap tests
// don't create them one HTTP call at a time.
func seedOpenSessions(t *testing.T, c *cluster, tenantID, projectID int64, n int64) {
	t.Helper()
	ctx := context.Background()
	var hostID int64
	require.NoError(t, c.bootstrapPool.QueryRow(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id) VALUES ($1,$2,'cap_host') RETURNING id`,
		tenantID, projectID).Scan(&hostID))
	_, err := c.bootstrapPool.Exec(ctx,
		`INSERT INTO game_session (id, join_code, tenant_id, project_id, host_player_id, state, props, max_players, expires_at)
		 SELECT 'gs_cap_' || lpad(g::text, 5, '0'), 'C' || lpad(g::text, 5, '0'), $1, $2, $3, 'open', '{}', 2, now() + interval '4 hours'
		 FROM generate_series(1, $4) AS g`,
		tenantID, projectID, hostID, n)
	require.NoError(t, err)
}

func TestGameSession_hard_cap_rejects_overflow_without_enforcement(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	seedOpenSessions(t, c, tenantID, projectID, gamesession.SessionsHardCap)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
		map[string]any{"public_addr": addr("1.2.3.4", 9000)})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(body))
}

func TestGameSession_quota_caps_enforced_tenant_at_class_limit(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	ctx := context.Background()
	_, err := c.bootstrapPool.Exec(ctx,
		`UPDATE tenants SET enforce_quotas = true WHERE id = $1`, tenantID)
	require.NoError(t, err)
	seedOpenSessions(t, c, tenantID, projectID,
		quota.LimitsForClass(tenant.Tier0).OpenSessionsPerProject)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
		map[string]any{"public_addr": addr("1.2.3.4", 9000)})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(body))
}

func TestGameSession_quota_override_replaces_class_limit(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	// tier_0 allows 500 open sessions; the override lowers it to 3, so the
	// fourth create must be refused.
	ctx := context.Background()
	_, err := c.bootstrapPool.Exec(ctx,
		`UPDATE tenants SET enforce_quotas = true WHERE id = $1`, tenantID)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(ctx,
		`INSERT INTO tenant_quota_overrides (tenant_id, axis, "limit") VALUES ($1, 'open_sessions', 3)`,
		tenantID)
	require.NoError(t, err)
	seedOpenSessions(t, c, tenantID, projectID, 3)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
		map[string]any{"public_addr": addr("1.2.3.4", 9000)})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(body))
}

func TestGameSession_expired_sessions_do_not_count_toward_cap(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	// 2 live + 5 expired open sessions against a limit of 3: only live
	// sessions may count, so the create must succeed.
	ctx := context.Background()
	_, err := c.bootstrapPool.Exec(ctx,
		`UPDATE tenants SET enforce_quotas = true WHERE id = $1`, tenantID)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(ctx,
		`INSERT INTO tenant_quota_overrides (tenant_id, axis, "limit") VALUES ($1, 'open_sessions', 3)`,
		tenantID)
	require.NoError(t, err)
	seedOpenSessions(t, c, tenantID, projectID, 2)

	var hostID int64
	require.NoError(t, c.bootstrapPool.QueryRow(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id) VALUES ($1,$2,'exp_host') RETURNING id`,
		tenantID, projectID).Scan(&hostID))
	_, err = c.bootstrapPool.Exec(ctx,
		`INSERT INTO game_session (id, join_code, tenant_id, project_id, host_player_id, state, props, max_players, expires_at)
		 SELECT 'gs_exp_' || lpad(g::text, 5, '0'), 'X' || lpad(g::text, 5, '0'), $1, $2, $3, 'open', '{}', 2, now() - interval '1 hour'
		 FROM generate_series(1, 5) AS g`,
		tenantID, projectID, hostID)
	require.NoError(t, err)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
		map[string]any{"public_addr": addr("1.2.3.4", 9000)})
	assert.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
}

func TestGameSession_quota_ignored_for_unenforced_tenant(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	// At the tier_0 class limit but enforce_quotas=false: only the hard cap
	// applies, so creation must still succeed.
	seedOpenSessions(t, c, tenantID, projectID,
		quota.LimitsForClass(tenant.Tier0).OpenSessionsPerProject)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
		map[string]any{"public_addr": addr("1.2.3.4", 9000)})
	assert.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
}

// ── size limits ─────────────────────────────────────────────────────────────

// jsonOfSize returns a JSON object of exactly n bytes. It has ASCII letters
// only, so the request encoder does not change its size.
func jsonOfSize(n int) json.RawMessage {
	const frame = `{"k":""}`
	return json.RawMessage(`{"k":"` + strings.Repeat("a", n-len(frame)) + `"}`)
}

func heartbeatWithQoS(t *testing.T, baseURL, apiKey, token, sessionID string, size int) (*http.Response, []byte) {
	t.Helper()
	return authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/heartbeat", baseURL, sessionID), apiKey, token,
		map[string]any{"qos": jsonOfSize(size)})
}

func problemDetail(t *testing.T, body []byte) string {
	t.Helper()
	var problem struct {
		Detail string `json:"detail"`
	}
	require.NoError(t, json.Unmarshal(body, &problem), string(body))
	return problem.Detail
}

func TestGameSession_create_should_limit_props_size(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")

	cases := []struct {
		name string
		size int
		want int
	}{
		{"should_accept_props_at_the_limit", gamesession.DefaultMaxPropsBytes, http.StatusCreated},
		{"should_refuse_props_one_byte_over_the_limit", gamesession.DefaultMaxPropsBytes + 1, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
				map[string]any{"public_addr": addr("1.2.3.4", 9000), "props": jsonOfSize(tc.size)})

			assert.Equal(t, tc.want, resp.StatusCode, string(body))
		})
	}
}

func TestGameSession_create_should_name_props_and_the_limit_when_props_are_too_large(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")

	_, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
		map[string]any{"public_addr": addr("1.2.3.4", 9000), "props": jsonOfSize(gamesession.DefaultMaxPropsBytes + 1)})

	assert.Equal(t, fmt.Sprintf("props must not exceed %d bytes", gamesession.DefaultMaxPropsBytes), problemDetail(t, body))
}

func TestGameSession_heartbeat_should_limit_qos_size(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tok, 2)

	cases := []struct {
		name string
		size int
		want int
	}{
		{"should_accept_qos_at_the_limit", gamesession.DefaultMaxQoSBytes, http.StatusOK},
		{"should_refuse_qos_one_byte_over_the_limit", gamesession.DefaultMaxQoSBytes + 1, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := heartbeatWithQoS(t, srv.URL, "k", tok, sess.SessionID, tc.size)

			assert.Equal(t, tc.want, resp.StatusCode, string(body))
		})
	}
}

func TestGameSession_heartbeat_should_name_qos_and_the_limit_when_qos_is_too_large(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tok, 2)

	_, body := heartbeatWithQoS(t, srv.URL, "k", tok, sess.SessionID, gamesession.DefaultMaxQoSBytes+1)

	assert.Equal(t, fmt.Sprintf("qos must not exceed %d bytes", gamesession.DefaultMaxQoSBytes), problemDetail(t, body))
}

func TestGameSession_heartbeat_should_keep_the_stored_qos_when_qos_is_too_large(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	tok, playerID := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tok, 2)

	heartbeatWithQoS(t, srv.URL, "k", tok, sess.SessionID, gamesession.DefaultMaxQoSBytes+1)

	var stored string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT qos::text FROM game_session_peer WHERE session_id = $1 AND player_id = $2`,
		sess.SessionID, playerID).Scan(&stored))
	assert.Equal(t, "{}", stored)
}

func TestGameSession_create_should_limit_title_id_length(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")

	cases := []struct {
		name   string
		length int
		want   int
	}{
		{"should_accept_title_id_of_128_characters", 128, http.StatusCreated},
		{"should_refuse_title_id_of_129_characters", 129, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
				map[string]any{"public_addr": addr("1.2.3.4", 9000), "title_id": strings.Repeat("t", tc.length)})

			assert.Equal(t, tc.want, resp.StatusCode, string(body))
		})
	}
}

func TestGameSession_size_limits_of_zero_should_accept_larger_values(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServerWith(t, c, func(d *httpapi.Deps) {
		d.GameSessions = gamesession.NewService(d.Pool).WithMaxPropsBytes(0).WithMaxQoSBytes(0)
	})
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tok, 2)

	t.Run("should_accept_props_over_the_default_limit", func(t *testing.T) {
		resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/game-session", "k", tok,
			map[string]any{"public_addr": addr("1.2.3.4", 9000), "props": jsonOfSize(gamesession.DefaultMaxPropsBytes + 1)})

		assert.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	})
	t.Run("should_accept_qos_over_the_default_limit", func(t *testing.T) {
		resp, body := heartbeatWithQoS(t, srv.URL, "k", tok, sess.SessionID, gamesession.DefaultMaxQoSBytes+1)

		assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	})
}

// createSessionStatus sends one create request and returns only its status.
func createSessionStatus(t *testing.T, baseURL, token string, props map[string]any) int {
	t.Helper()
	resp, _ := authedReq(t, http.MethodPost, baseURL+"/v1/game-session", "k", token,
		map[string]any{"public_addr": addr("1.2.3.4", 9000), "props": props})
	return resp.StatusCode
}

func TestGameSession_one_player_should_not_use_all_sessions_of_the_project(t *testing.T) {
	for name, props := range map[string]map[string]any{
		"plain sessions": {"map": "arena"},
		"sessions with the flag of the matchmaker": {"matchmade": true},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			srv := newServerForCluster(t, c)
			host, _ := anonymousLoginWithID(t, srv.URL, "k")
			other, _ := anonymousLoginWithID(t, srv.URL, "k")
			for range 10 {
				require.Equal(t, http.StatusCreated, createSessionStatus(t, srv.URL, host, props))
			}

			got := []int{createSessionStatus(t, srv.URL, host, props), createSessionStatus(t, srv.URL, other, props)}

			assert.Equal(t, []int{http.StatusTooManyRequests, http.StatusCreated}, got, "the host, then another player")
		})
	}
}

func TestGameSession_a_host_at_the_limit_should_create_again_after_a_session_ends(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	host, _ := anonymousLoginWithID(t, srv.URL, "k")
	first := createSession(t, srv.URL, "k", host, 2)
	for range 9 {
		createSession(t, srv.URL, "k", host, 2)
	}
	require.Equal(t, http.StatusTooManyRequests, createSessionStatus(t, srv.URL, host, nil))
	resp, body := authedReq(t, http.MethodDelete, srv.URL+"/v1/game-session/"+first.SessionID, "k", host, nil)
	require.Less(t, resp.StatusCode, 300, string(body))

	assert.Equal(t, http.StatusCreated, createSessionStatus(t, srv.URL, host, nil))
}

func TestGameSession_matches_should_not_count_toward_the_limit_of_the_host(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	host, hostID := anonymousLoginWithID(t, srv.URL, "k")
	_, otherID := anonymousLoginWithID(t, srv.URL, "k")
	for range 11 {
		matchSession(t, c, tenantID, projectID, []int64{hostID, otherID})
	}

	assert.Equal(t, http.StatusCreated, createSessionStatus(t, srv.URL, host, nil))
}

// ── presence ────────────────────────────────────────────────────────────────

func TestPresence_accepts_custom_status_rejects_empty(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")

	resp, body := authedReq(t, http.MethodPut, srv.URL+"/v1/presence", "k", tok,
		map[string]string{"status": "watching_replay"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	// 32-rune multibyte status (96 bytes) must be accepted: the schema bound is
	// counted in runes, not bytes.
	resp, body = authedReq(t, http.MethodPut, srv.URL+"/v1/presence", "k", tok,
		map[string]string{"status": strings.Repeat("あ", 32)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	resp, body = authedReq(t, http.MethodPut, srv.URL+"/v1/presence", "k", tok,
		map[string]string{"status": ""})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(body))
}

// ── game invites (by email) ─────────────────────────────────────────────────

func TestGameInvite_requires_friendship(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokA, _ := anonymousLoginWithID(t, srv.URL, "k")
	_, idB := anonymousLoginWithID(t, srv.URL, "k")
	setPlayerEmail(t, c, idB, "b@example.com")
	sess := createSession(t, srv.URL, "k", tokA, 4)

	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/invite", "k", tokA,
		map[string]string{"to_email": "b@example.com", "session_id": sess.SessionID})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))
}

func TestGameInvite_requires_sender_membership(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokA, idA := anonymousLoginWithID(t, srv.URL, "k")
	tokB, idB := anonymousLoginWithID(t, srv.URL, "k")
	tokC, _ := anonymousLoginWithID(t, srv.URL, "k")
	setPlayerEmail(t, c, idB, "b2@example.com")
	makeFriends(t, c, srv.URL, "k", idA, tokA, idB, tokB)

	// C owns the session; A is friends with B but is NOT in C's session.
	sess := createSession(t, srv.URL, "k", tokC, 4)

	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/invite", "k", tokA,
		map[string]string{"to_email": "b2@example.com", "session_id": sess.SessionID})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))
}

func TestGameInvite_happy_path_by_email(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokA, idA := anonymousLoginWithID(t, srv.URL, "k")
	tokB, idB := anonymousLoginWithID(t, srv.URL, "k")
	setPlayerEmail(t, c, idA, "alice@example.com")
	setPlayerEmail(t, c, idB, "bob@example.com")
	makeFriends(t, c, srv.URL, "k", idA, tokA, idB, tokB)
	sess := createSession(t, srv.URL, "k", tokA, 4)

	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/invite", "k", tokA,
		map[string]string{"to_email": "bob@example.com", "session_id": sess.SessionID})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	var created struct {
		InviteID int64 `json:"invite_id"`
	}
	require.NoError(t, json.Unmarshal(body, &created))
	assert.Positive(t, created.InviteID)

	// B sees the invite, with the sender's email.
	resp, body = authedReq(t, http.MethodGet, srv.URL+"/v1/invite", "k", tokB, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var inbox struct {
		Invites []struct {
			InviteID  int64  `json:"invite_id"`
			FromEmail string `json:"from_email"`
			SessionID string `json:"session_id"`
		} `json:"invites"`
	}
	require.NoError(t, json.Unmarshal(body, &inbox))
	require.Len(t, inbox.Invites, 1)
	assert.Equal(t, created.InviteID, inbox.Invites[0].InviteID)
	assert.Equal(t, "alice@example.com", inbox.Invites[0].FromEmail)

	// B dismisses it.
	resp, _ = authedReq(t, http.MethodDelete,
		fmt.Sprintf("%s/v1/invite/%d", srv.URL, created.InviteID), "k", tokB, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	resp, body = authedReq(t, http.MethodGet, srv.URL+"/v1/invite", "k", tokB, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &inbox))
	assert.Empty(t, inbox.Invites)
}

func TestGameInvite_unknown_email_404(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokA, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tokA, 4)

	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/invite", "k", tokA,
		map[string]string{"to_email": "nobody@example.com", "session_id": sess.SessionID})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
}

// ── friends enrichment + profile xuid ───────────────────────────────────────

func TestFriends_enriched_with_email_xuid_presence(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokA, idA := anonymousLoginWithID(t, srv.URL, "k")
	tokB, idB := anonymousLoginWithID(t, srv.URL, "k")
	makeFriends(t, c, srv.URL, "k", idA, tokA, idB, tokB)

	// B sets presence in this project.
	resp, body := authedReq(t, http.MethodPut, srv.URL+"/v1/presence", "k", tokB,
		map[string]string{"status": "in_match"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	// A lists friends — the friend entry carries the account email/display name
	// and the friend's presence resolved via their player in this project.
	resp, body = authedReq(t, http.MethodGet, srv.URL+"/v1/friends/", "k", tokA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var list struct {
		Items []struct {
			AccountID string  `json:"account_id"`
			PlayerID  *int64  `json:"player_id"`
			Email     *string `json:"email"`
			Presence  *struct {
				Status string `json:"status"`
			} `json:"presence"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(body, &list))
	require.Len(t, list.Items, 1)
	assert.NotEmpty(t, list.Items[0].AccountID)
	require.NotNil(t, list.Items[0].Email)
	assert.Equal(t, fmt.Sprintf("linked-%d@example.com", idB), *list.Items[0].Email)
	require.NotNil(t, list.Items[0].PlayerID)
	assert.Equal(t, idB, *list.Items[0].PlayerID)
	require.NotNil(t, list.Items[0].Presence)
	assert.Equal(t, "in_match", list.Items[0].Presence.Status)
}

func TestFriends_empty_returns_array_not_null(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, id := anonymousLoginWithID(t, srv.URL, "k")
	linkPlayerAccount(t, c, id)
	resp, body := authedReq(t, http.MethodGet, srv.URL+"/v1/friends/", "k", tok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Contains(t, string(body), `"items":[]`)
}

// TestFriends_unlinked_player_gets_403 proves an anonymous / unlinked player
// is told how a player gets the account link before using friends.
func TestFriends_unlinked_player_gets_403(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := authedReq(t, http.MethodGet, srv.URL+"/v1/friends/", "k", tok, nil)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Contains(t, string(body), noAccountLinkText)
}

func TestProfile_xuid_uniqueness_conflict(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	tokA, _ := anonymousLoginWithID(t, srv.URL, "k")
	tokB, _ := anonymousLoginWithID(t, srv.URL, "k")

	resp, _ := authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "k", tokA,
		map[string]string{"xuid": "dup"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	resp, body := authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "k", tokB,
		map[string]string{"xuid": "dup"})
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
}

// A game that crashed did not end its sessions. They must not keep the player
// from hosting, and they must not stay open next to the new one.
func TestGameSession_should_end_a_silent_session_of_the_host_at_the_limit(t *testing.T) {
	for name, tc := range map[string]struct {
		silence string
		status  int
	}{
		"the games crashed":          {"10 minutes", http.StatusCreated},
		"the sessions still answer":  {"0 minutes", http.StatusTooManyRequests},
		"a short break of the peers": {"1 minute", http.StatusTooManyRequests},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			srv := newServerForCluster(t, c)
			host, _ := anonymousLoginWithID(t, srv.URL, "k")
			for range 10 {
				require.Equal(t, http.StatusCreated, createSessionStatus(t, srv.URL, host, nil))
			}
			_, err := c.bootstrapPool.Exec(t.Context(), `WITH s AS (UPDATE game_session SET created_at = now() - interval '20 minutes')
				UPDATE game_session_peer SET last_seen = now() - $1::text::interval`, tc.silence)
			require.NoError(t, err)

			status := createSessionStatus(t, srv.URL, host, nil)

			assert.Equal(t, tc.status, status)
			assert.Equal(t, 10, countSQL(t, c, `SELECT count(*) FROM game_session WHERE state <> 'ended'`))
		})
	}
}
