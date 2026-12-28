//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (p *socialPair) gameInvite(t *testing.T, token, email, session string) {
	t.Helper()
	resp, body := authedReq(t, http.MethodPost, p.url+"/v1/invite", "k", token, map[string]any{"to_email": email, "session_id": session})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
}

// Member C is a friend of B and invites B to the private session of A. The
// session shows the network address of A.
func TestGameInvite_of_a_member_should_not_admit_a_player_whom_the_host_blocked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block bool
		want  int
	}{{"no block", false, http.StatusOK}, {"the host blocked the player", true, http.StatusNotFound}} {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			p := newSocialPair(t)
			tokC, idC := anonymousLoginWithID(t, p.url, "k")
			linkPlayerAccount(t, p.c, idC)
			accC := p.account(t, idC)
			setPlayerEmail(t, p.c, p.idB, "b@example.com")
			setPlayerEmail(t, p.c, idC, "c@example.com")
			p.setEdge(t, p.accA, accC, "accepted")
			p.setEdge(t, accC, p.accB, "accepted")
			resp, body := authedReq(t, http.MethodPost, p.url+"/v1/game-session", "k", p.tokA,
				map[string]any{"public_addr": addr("1.2.3.4", 9000), "max_players": 4, "private": true})
			require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
			var sess sessionResp
			require.NoError(t, json.Unmarshal(body, &sess))
			p.gameInvite(t, p.tokA, "c@example.com", sess.SessionID)
			resp, body = authedReq(t, http.MethodPost, p.url+"/v1/game-session/"+sess.SessionID+"/join", "k", tokC,
				map[string]any{"public_addr": addr("9.9.9.9", 9002)})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			if tc.block {
				require.Equal(t, http.StatusOK, p.friend(t, p.tokA, p.idB, "block"))
			}
			p.gameInvite(t, tokC, "b@example.com", sess.SessionID)

			// Act
			resp, _ = authedReq(t, http.MethodGet, p.url+"/v1/game-session/"+sess.SessionID, "k", p.tokB, nil)

			// Assert
			assert.Equal(t, tc.want, resp.StatusCode)
		})
	}
}
