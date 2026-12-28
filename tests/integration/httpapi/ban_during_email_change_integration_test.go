//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/httpapi"
)

const otherMailbox = "second-mailbox@example.test"

// emailChange is a person with a player account and a player with no link to
// it in the second game. The person holds a code for a second mailbox.
type emailChange struct {
	url, token, code string
	ban              func()
}

func seedEmailChange(t *testing.T) emailChange {
	t.Helper()
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "first-game")
	secondProject := seedProjectWithAPIKey(t, c, tenantID, "second-game")
	adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	srv, rec := newControlPanelAndPlayerServerWithDeps(t, c, controlpanel.Config{
		Mount: true, BaseURL: "http://app.example.test", MailFrom: "no-reply@example.test",
	}, branchAllowAllLimiter{}, func(d *httpapi.Deps) { d.RequestTimeout = 15 * time.Second })
	signupVerifiedPlayer(t, srv.URL, "first-game", rec, linkOwnerMail, linkOwnerPW)
	second := signupVerifiedPlayer(t, srv.URL, "second-game", rec, linkOwnerMail, linkClientPW)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")
	mails := len(rec.Snapshot())
	require.Less(t, patchEmail(t, srv.URL, "second-game", second.AccessToken, otherMailbox), http.StatusMultipleChoices)
	code, ok := mailedCodeSince(t, rec, mails)
	require.True(t, ok, "the second mailbox must get a code")
	return emailChange{url: srv.URL, token: second.AccessToken, code: code, ban: func() {
		banInControlPanel(t, srv.URL, cookie, csrf, tenantID, secondProject, second.PlayerID)
	}}
}

// slowVerify sends the headers of a verify. The returned function sends the
// body and returns the status. The server checks the session when it has the
// headers and reads the body after that.
func slowVerify(t *testing.T, p emailChange) func() int {
	t.Helper()
	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, p.url+"/v1/auth/verify", pr)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer second-game")
	req.Header.Set("X-Session-Token", p.token)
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
	body, err := json.Marshal(map[string]string{"email": otherMailbox, "code": p.code, "password": linkClientPW})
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

// The verify passed the session check before the ban.
func TestAccountLink_a_ban_that_arrives_during_an_email_change_should_stop_the_player(t *testing.T) {
	p := seedEmailChange(t)

	finish := slowVerify(t, p)
	p.ban()
	require.Equal(t, http.StatusForbidden, loginStatus(t, p.url, "second-game", linkOwnerMail, linkClientPW), "the ban must work first")
	t.Logf("verify after the ban: %d", finish())

	assert.NotEqual(t, http.StatusOK, loginStatus(t, p.url, "second-game", otherMailbox, linkClientPW),
		"the banned player signs in again with a second mailbox")
}

// Control: a verify that starts after the ban is refused.
func TestAccountLink_control_a_ban_before_an_email_change_should_stop_the_player(t *testing.T) {
	p := seedEmailChange(t)

	p.ban()
	t.Logf("verify after the ban: %d", slowVerify(t, p)())

	assert.NotEqual(t, http.StatusOK, loginStatus(t, p.url, "second-game", otherMailbox, linkClientPW))
}
