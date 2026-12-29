//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A person who holds the older token of a sign-in sends it while the player is
// disabled. The newer token must not work after the enable.
func TestDisabledPlayer_should_have_no_session_after_an_old_refresh_token_came_back(t *testing.T) {
	for _, path := range []string{"/v1/auth/logout", "/v1/auth/refresh"} {
		t.Run(path, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
			srv, rec := newFullStackServer(t, c)
			sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "p@example.com", "supersecret")
			resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/refresh", "pw", map[string]string{"refresh_token": sess.RefreshToken})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var newer authSession
			require.NoError(t, json.Unmarshal(body, &newer))
			setDisabled := func(at string) {
				_, err := c.bootstrapPool.Exec(t.Context(), `UPDATE project_players SET disabled_at = `+at+` WHERE id = $1`, sess.PlayerID)
				require.NoError(t, err)
			}

			setDisabled("now()")
			doJSON(t, http.MethodPost, srv.URL+path, "pw", map[string]string{"refresh_token": sess.RefreshToken})
			disabled := refreshStatus(t, srv.URL, "pw", newer.RefreshToken)
			setDisabled("NULL")

			assert.Equal(t, []int{http.StatusUnauthorized, http.StatusUnauthorized},
				[]int{disabled, refreshStatus(t, srv.URL, "pw", newer.RefreshToken)})
		})
	}
}
