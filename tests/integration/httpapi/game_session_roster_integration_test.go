//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/gamesession"
)

// goSilent moves last_seen of a peer back by 31 seconds: the player sent no
// heartbeat for longer than the 30-second activity window.
func goSilent(t *testing.T, c *cluster, sessionID string, players ...int64) {
	t.Helper()
	tag, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE game_session_peer SET last_seen = now() - interval '31 seconds'
		 WHERE session_id = $1 AND player_id = ANY($2)`, sessionID, players)
	require.NoError(t, err)
	require.Equal(t, int64(len(players)), tag.RowsAffected())
}

func sessionCall(t *testing.T, baseURL, token, sessionID, call string) (int, sessionResp) {
	t.Helper()
	body := map[string]any{}
	if call == "join" {
		body["public_addr"] = addr("5.6.7.8", 9001)
	}
	resp, raw := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/game-session/%s/%s", baseURL, sessionID, call), "k", token, body)
	var out sessionResp
	_ = json.Unmarshal(raw, &out)
	t.Logf("%s -> %d, peers in answer %d", call, resp.StatusCode, len(out.Peers))
	return resp.StatusCode, out
}

func TestGameSession_roster_should_not_exceed_max_players(t *testing.T) {
	for _, tc := range []struct {
		name             string
		hostBeatsBetween bool
	}{
		{"when_a_silent_peer_heartbeats_after_its_place_was_taken", false},
		{"when_the_host_heartbeats_before_the_silent_peer", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			srv := newServerForCluster(t, c)
			tokHost, _ := anonymousLoginWithID(t, srv.URL, "k")
			tokA, idA := anonymousLoginWithID(t, srv.URL, "k")
			tokB, _ := anonymousLoginWithID(t, srv.URL, "k")
			sess := createSession(t, srv.URL, "k", tokHost, 2)
			status, _ := sessionCall(t, srv.URL, tokA, sess.SessionID, "join")
			require.Equal(t, http.StatusOK, status)

			goSilent(t, c, sess.SessionID, idA)
			status, _ = sessionCall(t, srv.URL, tokB, sess.SessionID, "join")
			require.Equal(t, http.StatusOK, status)
			if tc.hostBeatsBetween {
				_, _ = sessionCall(t, srv.URL, tokHost, sess.SessionID, "heartbeat")
			}
			status, _ = sessionCall(t, srv.URL, tokA, sess.SessionID, "heartbeat")
			assert.Equal(t, http.StatusConflict, status, "the place of the silent peer is taken")

			_, got := sessionCall(t, srv.URL, tokHost, sess.SessionID, "heartbeat")
			assert.LessOrEqual(t, len(got.Peers), 2, "a session with max_players 2 must not have more active peers")
		})
	}
}

// matchSession makes the session with the production path of the matchmaker.
func matchSession(t *testing.T, c *cluster, tenantID, projectID int64, players []int64) string {
	t.Helper()
	ctx := db.WithTenant(context.Background(), tenantID)
	adapter := gamesession.NewMatchAdapter(gamesession.NewService(db.NewPool(c.appPool)))
	id, _, err := adapter.CreateMatchSession(ctx, projectID, "duel", players)
	require.NoError(t, err)
	return id
}

func TestGameSession_a_matched_player_should_be_able_to_join(t *testing.T) {
	for _, tc := range []struct {
		name      string
		joinFirst bool // the player joins once, then has a 31-second connection loss
		hostBeats bool // false is the control: no other member heartbeats
	}{
		{"when_the_player_joins_31_seconds_after_the_match", false, true},
		{"when_the_player_comes_back_after_31_seconds", true, true},
		{"control_when_no_heartbeat_ran_in_between", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startCluster(t)
			tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			srv := newServerForCluster(t, c)
			tokHost, idHost := anonymousLoginWithID(t, srv.URL, "k")
			tokA, idA := anonymousLoginWithID(t, srv.URL, "k")
			sessionID := matchSession(t, c, tenantID, projectID, []int64{idHost, idA})
			status, _ := sessionCall(t, srv.URL, tokHost, sessionID, "join")
			require.Equal(t, http.StatusOK, status)
			if tc.joinFirst {
				status, _ = sessionCall(t, srv.URL, tokA, sessionID, "join")
				require.Equal(t, http.StatusOK, status)
			}

			goSilent(t, c, sessionID, idA)
			if tc.hostBeats {
				status, _ = sessionCall(t, srv.URL, tokHost, sessionID, "heartbeat")
				require.Equal(t, http.StatusOK, status)
			}

			status, _ = sessionCall(t, srv.URL, tokA, sessionID, "join")
			assert.Equal(t, http.StatusOK, status, "the session admits exactly the matched players")
		})
	}
}

// After an API outage of more than 30 seconds each peer of a session is
// silent, and all clients heartbeat at the same time. No lock is forced.
func TestGameSession_members_should_keep_their_place_after_an_outage(t *testing.T) {
	t.Run("of_31_seconds", func(t *testing.T) { outage(t, true, true) })
	t.Run("of_31_seconds_in_a_public_session", func(t *testing.T) { outage(t, true, false) })
	t.Run("control_with_no_outage", func(t *testing.T) { outage(t, false, true) })
}

func outage(t *testing.T, silent, private bool) {
	t.Helper()
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	const players, rounds = 4, 20
	tokens, ids := make([]string, players), make([]int64, players)
	for i := range players {
		tokens[i], ids[i] = anonymousLoginWithID(t, srv.URL, "k")
	}
	count := map[int]int{}
	for range rounds {
		sessionID := matchSession(t, c, tenantID, projectID, ids)
		_, err := c.bootstrapPool.Exec(context.Background(), `UPDATE game_session SET private = $2 WHERE id = $1`, sessionID, private)
		require.NoError(t, err)
		if silent {
			goSilent(t, c, sessionID, ids...)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		start := make(chan struct{})
		for i := range players {
			wg.Go(func() {
				<-start
				resp, _ := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/game-session/%s/heartbeat", srv.URL, sessionID), "k", tokens[i], map[string]any{})
				mu.Lock()
				defer mu.Unlock()
				count[resp.StatusCode]++
			})
		}
		close(start)
		wg.Wait()
	}
	var deadlocks int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&deadlocks))
	t.Logf("heartbeat status codes of %d requests: %v, database deadlocks: %d", players*rounds, count, deadlocks)

	assert.Equal(t, map[int]int{http.StatusOK: players * rounds}, count)
}

// The previous release does not refuse a silent peer whose place was taken, so
// a session can have one active peer too many during a deploy.
func TestGameSession_an_overbooked_session_should_keep_its_active_members(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)
	tokHost, _ := anonymousLoginWithID(t, srv.URL, "k")
	tokA, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", tokHost, 2)
	status, _ := sessionCall(t, srv.URL, tokA, sess.SessionID, "join")
	require.Equal(t, http.StatusOK, status)
	_, err := c.bootstrapPool.Exec(context.Background(), `UPDATE game_session SET max_players = 1 WHERE id = $1`, sess.SessionID)
	require.NoError(t, err)

	host, _ := sessionCall(t, srv.URL, tokHost, sess.SessionID, "heartbeat")
	guest, _ := sessionCall(t, srv.URL, tokA, sess.SessionID, "heartbeat")

	assert.Equal(t, []int{http.StatusOK, http.StatusOK}, []int{host, guest})
}
