//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// anonymousSession signs in a new anonymous player.
func anonymousSession(t *testing.T, srvURL, apiKey string) authSession {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, srvURL+"/v1/auth/anonymous", apiKey, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var s authSession
	require.NoError(t, json.Unmarshal(body, &s))
	return s
}

// rotateSession refreshes the token and returns the session that replaces it.
func rotateSession(t *testing.T, srvURL, apiKey, refreshToken string) authSession {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, srvURL+"/v1/auth/refresh", apiKey,
		map[string]string{"refresh_token": refreshToken})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var s authSession
	require.NoError(t, json.Unmarshal(body, &s))
	return s
}

func logoutStatus(t *testing.T, srvURL, apiKey, refreshToken string) int {
	t.Helper()
	resp, _ := doJSON(t, http.MethodPost, srvURL+"/v1/auth/logout", apiKey,
		map[string]string{"refresh_token": refreshToken})
	return resp.StatusCode
}

// Two games of one studio. The key of one game must not end a session of the
// other game, with a live token or with a token that a refresh replaced.
func TestLogout_should_change_nothing_for_a_token_of_another_project(t *testing.T) {
	tests := []struct {
		name    string
		rotated bool
	}{
		{"live token", false},
		{"token that a refresh replaced", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := startCluster(t)
			tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "game-a")
			seedProjectWithAPIKey(t, c, tenantID, "game-b")
			srv, _ := newFullStackServer(t, c)
			sent := anonymousSession(t, srv.URL, "game-a")
			newest := sent
			if tc.rotated {
				newest = rotateSession(t, srv.URL, "game-a", sent.RefreshToken)
			}

			status := logoutStatus(t, srv.URL, "game-b", sent.RefreshToken)

			assert.Equal(t, []int{http.StatusNoContent, http.StatusOK},
				[]int{status, refreshStatus(t, srv.URL, "game-a", newest.RefreshToken)},
				"logout through the key of the other game, then refresh in the own game")
		})
	}
}

// A key with no project names no game, so it ends no session of the studio.
func TestLogout_should_refuse_a_key_with_no_project(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "game-a")
	seedAPIKey(t, c.bootstrapPool, tenantID, nil, "studio-key", "secret")
	srv, _ := newFullStackServer(t, c)
	sess := anonymousSession(t, srv.URL, "game-a")

	status := logoutStatus(t, srv.URL, "studio-key", sess.RefreshToken)

	assert.Equal(t, []int{http.StatusBadRequest, http.StatusOK},
		[]int{status, refreshStatus(t, srv.URL, "game-a", sess.RefreshToken)},
		"logout through the key with no project, then refresh in the game")
}

// The owner logs out with a token that a second holder has rotated. The host
// caches epochs for an hour, so it refuses the access token at once only when
// the logout drops the cached epoch.
func TestLogout_should_end_every_session_of_the_player_when_a_refresh_replaced_the_token(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "old-token")
	srv, _ := newInvalidationHost(t, c)
	owner := anonymousSession(t, srv.URL, "old-token")
	newer := rotateSession(t, srv.URL, "old-token", owner.RefreshToken)
	profileStatus := func() int {
		resp, _ := authedReq(t, http.MethodGet, srv.URL+"/v1/profile", "old-token", newer.AccessToken, nil)
		return resp.StatusCode
	}
	require.Equal(t, http.StatusOK, profileStatus(), "the request that fills the epoch cache")

	status := logoutStatus(t, srv.URL, "old-token", owner.RefreshToken)

	assert.Equal(t, []int{http.StatusNoContent, http.StatusUnauthorized, http.StatusUnauthorized},
		[]int{status, profileStatus(), refreshStatus(t, srv.URL, "old-token", newer.RefreshToken)},
		"logout, then the newer access token, then the newer refresh token")
}

// A token with no live session gets the answer of a live one, and the logout
// leaves the other session of the player.
func TestLogout_should_answer_204_and_change_nothing_for_a_token_with_no_live_session(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "no-session")
	priv := seedCustomTokenKey(t, c, tenantID)
	srv, _ := newFullStackServer(t, c)
	signIn := func() authSession {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "no-session",
			map[string]string{"token": signCustomToken(t, priv, "two-devices")})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var s authSession
		require.NoError(t, json.Unmarshal(body, &s))
		return s
	}
	loggedOut, other := signIn(), signIn()
	require.Equal(t, http.StatusNoContent, logoutStatus(t, srv.URL, "no-session", loggedOut.RefreshToken))

	second := logoutStatus(t, srv.URL, "no-session", loggedOut.RefreshToken)
	unknown := logoutStatus(t, srv.URL, "no-session", "a-token-that-no-session-has")

	assert.Equal(t, []int{http.StatusNoContent, http.StatusNoContent, http.StatusOK},
		[]int{second, unknown, refreshStatus(t, srv.URL, "no-session", other.RefreshToken)},
		"second logout, unknown token, then refresh of the other session")
}

// A disable by staff keeps the sessions of the player, and they work again
// after an enable. A logout between the two must still end its session.
func TestLogout_should_end_the_session_of_a_player_that_is_disabled(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "disabled-logout")
	srv, _ := newFullStackServer(t, c)
	sess := anonymousSession(t, srv.URL, "disabled-logout")
	disablePlayer(t, c, sess.PlayerID)

	status := logoutStatus(t, srv.URL, "disabled-logout", sess.RefreshToken)

	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET disabled_at = NULL WHERE id = $1`, sess.PlayerID)
	require.NoError(t, err)
	assert.Equal(t, []int{http.StatusNoContent, http.StatusUnauthorized},
		[]int{status, refreshStatus(t, srv.URL, "disabled-logout", sess.RefreshToken)},
		"logout while disabled, then refresh after the enable")
}

// The statements of a refresh, not committed, while the logout runs. The
// logout waits for the rotation and then ends the token that it made.
func TestLogout_should_end_the_token_of_a_refresh_that_commits_during_the_logout(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "race")
	srv, _ := newFullStackServer(t, c)
	sess := anonymousSession(t, srv.URL, "race")
	ctx := context.Background()

	refresh := tenantTx(t, c, tenantID)
	rq := sqlcgen.New(refresh)
	oldHash := sha256.Sum256([]byte(sess.RefreshToken))
	row, err := rq.GetSessionByRefreshHash(ctx, sqlcgen.GetSessionByRefreshHashParams{ProjectID: projectID, RefreshHash: oldHash[:]})
	require.NoError(t, err)
	n, err := rq.RevokeSession(ctx, row.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	params := sessionParams(projectID, row.PlayerID, "rotated-in-flight")
	params.SessionGeneration = row.SessionGeneration
	_, err = rq.CreateSession(ctx, params)
	require.NoError(t, err)

	loggedOut := make(chan int, 1)
	go func() { loggedOut <- logoutStatus(t, srv.URL, "race", sess.RefreshToken) }()
	require.Eventually(t, func() bool {
		var waiting int
		err := c.bootstrapPool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%UPDATE sessions%'`).Scan(&waiting)
		return err == nil && waiting > 0
	}, 30*time.Second, 20*time.Millisecond, "the logout never waited for the refresh")
	require.NoError(t, refresh.Commit(ctx))
	require.Equal(t, http.StatusNoContent, <-loggedOut)

	assert.Equal(t, http.StatusUnauthorized, refreshStatus(t, srv.URL, "race", "rotated-in-flight"))
}
