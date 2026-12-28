//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type signalPollResponse struct {
	Signals []struct {
		ID            int64  `json:"id"`
		FromPlayerID  int64  `json:"from_player_id"`
		ToPlayerID    int64  `json:"to_player_id"`
		NegotiationID string `json:"negotiation_id"`
		Kind          string `json:"kind"`
		Payload       string `json:"payload"`
	} `json:"signals"`
}

func TestGameSessionSignals_areRecipientOnlyAndCursorBound(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	hostToken, hostID := anonymousLoginWithID(t, srv.URL, "k")
	guestToken, guestID := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", hostToken, 2)
	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/join", srv.URL, sess.SessionID), "k", guestToken,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	signalURL := fmt.Sprintf("%s/v1/game-session/%s/signals", srv.URL, sess.SessionID)
	resp, body = authedReq(t, http.MethodPost, signalURL, "k", hostToken, map[string]any{
		"to_player_id": guestID, "negotiation_id": "neg-1", "kind": "offer", "payload": "v=0",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	var sent struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(body, &sent))
	require.Positive(t, sent.ID)

	resp, body = authedReq(t, http.MethodGet, signalURL, "k", guestToken, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var polled signalPollResponse
	require.NoError(t, json.Unmarshal(body, &polled))
	require.Len(t, polled.Signals, 1)
	assert.Equal(t, hostID, polled.Signals[0].FromPlayerID)
	assert.Equal(t, guestID, polled.Signals[0].ToPlayerID)
	assert.Equal(t, "neg-1", polled.Signals[0].NegotiationID)
	assert.Equal(t, "offer", polled.Signals[0].Kind)
	assert.Equal(t, "v=0", polled.Signals[0].Payload)

	resp, body = authedReq(t, http.MethodGet,
		fmt.Sprintf("%s?after_id=%d", signalURL, sent.ID), "k", guestToken, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &polled))
	assert.Empty(t, polled.Signals)

	resp, body = authedReq(t, http.MethodGet, signalURL, "k", hostToken, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &polled))
	assert.Empty(t, polled.Signals, "sender must not read a recipient's signal")
}

func TestGameSessionSignals_rejectNonMembers(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newServerForCluster(t, c)

	hostToken, hostID := anonymousLoginWithID(t, srv.URL, "k")
	strangerToken, _ := anonymousLoginWithID(t, srv.URL, "k")
	sess := createSession(t, srv.URL, "k", hostToken, 2)
	signalURL := fmt.Sprintf("%s/v1/game-session/%s/signals", srv.URL, sess.SessionID)

	resp, body := authedReq(t, http.MethodGet, signalURL, "k", strangerToken, nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
	resp, body = authedReq(t, http.MethodPost, signalURL, "k", strangerToken, map[string]any{
		"to_player_id": hostID, "negotiation_id": "neg-1", "kind": "answer", "payload": "v=0",
	})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
}

func sendTestSignal(t *testing.T, srvURL, sessionID, key, token string, toPlayerID int64, sequence int) (*http.Response, []byte) {
	t.Helper()
	return authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/signals", srvURL, sessionID), key, token, map[string]any{
			"to_player_id": toPlayerID, "negotiation_id": fmt.Sprintf("neg-%d", sequence),
			"kind": "offer", "payload": "v=0",
		})
}

func TestGameSessionSignals_should_throttle_burst_before_db_insert(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "signal-burst")
	srv := newServerForCluster(t, c)
	hostToken, _ := anonymousLoginWithID(t, srv.URL, "signal-burst")
	guestToken, guestID := anonymousLoginWithID(t, srv.URL, "signal-burst")
	sess := createSession(t, srv.URL, "signal-burst", hostToken, 2)
	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/join", srv.URL, sess.SessionID), "signal-burst", guestToken,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	// The bucket holds 30 and refills one token every 2s, so a slow runner can
	// earn extra sends while the burst is in flight. Send until throttled and
	// allow for the refill instead of assuming the burst takes under 2s.
	const burst, maxSends = 30, 60
	started := time.Now()
	accepted := 0
	for i := range maxSends {
		resp, body = sendTestSignal(t, srv.URL, sess.SessionID, "signal-burst", hostToken, guestID, i)
		if resp.StatusCode != http.StatusCreated {
			break
		}
		accepted++
	}
	refilled := int(time.Since(started).Seconds() / 2)

	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(body))
	retry, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	require.NoError(t, err)
	assert.Positive(t, retry)
	assert.GreaterOrEqual(t, accepted, burst)
	assert.LessOrEqual(t, accepted, burst+refilled+1)
	var stored int
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`SELECT count(*) FROM game_session_signal WHERE session_id = $1`, sess.SessionID).Scan(&stored))
	assert.Equal(t, accepted, stored)
}

func TestGameSessionSignals_should_refund_tokens_for_failed_sends(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "signal-refund")
	srv := newServerForCluster(t, c)
	hostToken, _ := anonymousLoginWithID(t, srv.URL, "signal-refund")
	guestToken, guestID := anonymousLoginWithID(t, srv.URL, "signal-refund")
	sess := createSession(t, srv.URL, "signal-refund", hostToken, 2)

	// The recipient has not joined, so every send fails with 404 after taking
	// a token. Refunds must leave the complete burst available afterwards.
	for i := range 10 {
		resp, body := sendTestSignal(t, srv.URL, sess.SessionID, "signal-refund", hostToken, guestID, i)
		require.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
	}
	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/game-session/%s/join", srv.URL, sess.SessionID), "signal-refund", guestToken,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	for i := range 30 {
		resp, body = sendTestSignal(t, srv.URL, sess.SessionID, "signal-refund", hostToken, guestID, 100+i)
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	}

	var stored int
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`SELECT count(*) FROM game_session_signal WHERE session_id = $1`, sess.SessionID).Scan(&stored))
	assert.Equal(t, 30, stored)
}

// Two senders signal one player. The sender with the lower id commits last.
func TestGameSessionSignals_late_commit_should_not_lose_a_signal(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_commit_%v", late), func(t *testing.T) {
			c := startCluster(t)
			ctx := context.Background()
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			srv := newServerForCluster(t, c)
			tokA, _ := anonymousLoginWithID(t, srv.URL, "k")
			tokB, _ := anonymousLoginWithID(t, srv.URL, "k")
			tokR, idR := anonymousLoginWithID(t, srv.URL, "k")
			sess := createSession(t, srv.URL, "k", tokA, 3)
			for _, tok := range []string{tokB, tokR} {
				resp, body := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/game-session/%s/join", srv.URL, sess.SessionID), "k", tok,
					map[string]any{"public_addr": addr("5.6.7.8", 9001)})
				require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			}
			signalURL := fmt.Sprintf("%s/v1/game-session/%s/signals", srv.URL, sess.SessionID)
			send := func(tok, payload string) int {
				resp, _ := authedReq(t, http.MethodPost, signalURL, "k", tok, map[string]any{
					"to_player_id": idR, "negotiation_id": "n-" + payload, "kind": "offer", "payload": payload})
				return resp.StatusCode
			}
			poll := func(after int64) []string {
				resp, body := authedReq(t, http.MethodGet, fmt.Sprintf("%s?after_id=%d", signalURL, after), "k", tokR, nil)
				require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
				var got signalPollResponse
				require.NoError(t, json.Unmarshal(body, &got))
				var out []string
				for _, s := range got.Signals {
					out = append(out, s.Payload)
					after = max(after, s.ID)
				}
				return append(out, fmt.Sprint(after))
			}
			// The trigger only makes the COMMIT of the payload "slow" wait for the
			// test. It stands for a commit that takes some milliseconds.
			_, err := c.bootstrapPool.Exec(ctx, `CREATE FUNCTION slow_commit() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN IF NEW.payload = 'slow' THEN PERFORM pg_advisory_xact_lock(4242); END IF; RETURN NULL; END $$;
				CREATE CONSTRAINT TRIGGER slow_commit AFTER INSERT ON game_session_signal
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION slow_commit()`)
			require.NoError(t, err)
			hold, err := c.bootstrapPool.Acquire(ctx)
			require.NoError(t, err)
			defer hold.Release()
			if late {
				_, err = hold.Exec(ctx, `SELECT pg_advisory_lock(4242)`)
				require.NoError(t, err)
			}
			done := make(chan int, 1)
			go func() { done <- send(tokA, "slow") }()
			if late {
				require.Eventually(t, func() bool {
					var waiting bool
					err := c.bootstrapPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_database d ON d.oid = l.database
						WHERE d.datname = current_database() AND l.locktype = 'advisory' AND l.objid = 4242 AND NOT l.granted)`).Scan(&waiting)
					return err == nil && waiting
				}, 10*time.Second, 10*time.Millisecond)
			} else {
				require.Equal(t, http.StatusCreated, <-done)
			}
			fast := make(chan int, 1)
			go func() { fast <- send(tokB, "fast") }()
			fastStatus := 0
			select {
			case fastStatus = <-fast:
			case <-time.After(time.Second): // it waits for the first signal
			}
			first := poll(0)
			if late {
				_, err = hold.Exec(ctx, `SELECT pg_advisory_unlock(4242)`)
				require.NoError(t, err)
				require.Equal(t, http.StatusCreated, <-done) // the sender is told that it worked
			}
			if fastStatus == 0 {
				fastStatus = <-fast
			}
			require.Equal(t, http.StatusCreated, fastStatus)
			var cursor int64
			_, err = fmt.Sscan(first[len(first)-1], &cursor)
			require.NoError(t, err)

			second := poll(cursor)

			received := slices.Concat(first[:len(first)-1], second[:len(second)-1])
			assert.ElementsMatch(t, []string{"slow", "fast"}, received)
		})
	}
}
