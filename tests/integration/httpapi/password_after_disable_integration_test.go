//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/httpapi"
)

const newPW = "changed-password-9"

type disable struct {
	url, access string
	disable     func(enable string) int
}

func seedDisable(t *testing.T) disable {
	t.Helper()
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "first-game")
	adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	srv, rec := newControlPanelAndPlayerServerWithDeps(t, c, controlpanel.Config{
		Mount: true, BaseURL: "http://app.example.test", MailFrom: "no-reply@example.test",
	}, branchAllowAllLimiter{}, func(d *httpapi.Deps) { d.RequestTimeout = 15 * time.Second })
	s := signupVerifiedPlayer(t, srv.URL, "first-game", rec, linkOwnerMail, linkOwnerPW)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")
	return disable{url: srv.URL, access: s.AccessToken, disable: func(enable string) int {
		resp := postForm(t, noRedirectClient(), srv.URL+"/v1/control-panel"+playerDeleteBase(tenantID, projectID, s.PlayerID)+"/disable",
			url.Values{"_csrf": {csrf}, "enable": {enable}}, cookie)
		resp.Body.Close()
		return resp.StatusCode
	}}
}

// startChange sends the headers of a password change. The returned function
// sends the body and returns the status.
func (p disable) startChange(t *testing.T) func() int {
	t.Helper()
	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, p.url+"/v1/auth/password", pr)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer first-game")
	req.Header.Set("X-Session-Token", p.access)
	status := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			status <- 0
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	body, err := json.Marshal(map[string]string{"current_password": linkOwnerPW, "new_password": newPW})
	require.NoError(t, err)
	_, err = pw.Write(body[:1])
	require.NoError(t, err)
	time.Sleep(time.Second) // the headers reach the server and pass the session check
	return func() int {
		_, _ = pw.Write(body[1:])
		_ = pw.Close()
		return <-status
	}
}

func TestPassword_a_change_should_not_be_saved_after_the_player_was_disabled(t *testing.T) {
	// Arrange
	p := seedDisable(t)
	finish := p.startChange(t)
	require.Equal(t, http.StatusSeeOther, p.disable("false"))
	require.NotEqual(t, http.StatusOK, loginStatus(t, p.url, "first-game", linkOwnerMail, linkOwnerPW), "the player is disabled")

	// Act
	changed := finish()

	// Assert
	require.Equal(t, http.StatusSeeOther, p.disable("true"))
	t.Logf("change after the disable: %d", changed)
	assert.Equal(t, http.StatusOK, loginStatus(t, p.url, "first-game", linkOwnerMail, linkOwnerPW),
		"the password changed while the player was disabled")
}

// Control: the change starts after the disable.
func TestPassword_control_a_change_that_starts_after_the_disable_should_not_be_saved(t *testing.T) {
	p := seedDisable(t)
	require.Equal(t, http.StatusSeeOther, p.disable("false"))

	changed := p.startChange(t)()

	require.Equal(t, http.StatusUnauthorized, changed)
	require.Equal(t, http.StatusSeeOther, p.disable("true"))
	assert.Equal(t, http.StatusOK, loginStatus(t, p.url, "first-game", linkOwnerMail, linkOwnerPW))
}
