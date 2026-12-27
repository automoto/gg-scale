//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/httpapi"
)

// bannedPlayer is seedEmailChange with the parts that a test needs to start
// the ban by itself and to look at the player after it.
type bannedPlayer struct {
	c                             *cluster
	url, access, refresh, code    string
	cookie                        *http.Cookie
	csrf                          string
	tenantID, projectID, playerID int64
}

func seedBannedPlayer(t *testing.T) bannedPlayer {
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
	require.True(t, ok)
	return bannedPlayer{
		c: c, url: srv.URL, access: second.AccessToken, refresh: second.RefreshToken, code: code,
		cookie: cookie, csrf: csrf, tenantID: tenantID, projectID: secondProject, playerID: second.PlayerID,
	}
}

func (p bannedPlayer) verifyEmailChange(t *testing.T) int {
	t.Helper()
	resp, _ := authedReq(t, http.MethodPost, p.url+"/v1/auth/verify", "second-game", p.access,
		map[string]string{"email": otherMailbox, "code": p.code, "password": linkClientPW})
	return resp.StatusCode
}

func (p bannedPlayer) goBan(t *testing.T) <-chan int {
	t.Helper()
	done := make(chan int, 1)
	go func() { done <- banRequest(t, p.url, p.cookie, p.csrf, p.tenantID, p.projectID, p.playerID) }()
	return done
}

// The ban read the player and its address. Then the email change commits, and
// then the ban continues. Another request holds the account row, so the ban
// waits between the two steps.
func TestAccountLink_a_ban_should_stop_the_player_when_an_email_change_commits_during_the_ban(t *testing.T) {
	// Arrange
	p := seedBannedPlayer(t)
	ctx := context.Background()
	tx, err := p.c.bootstrapPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT 1 FROM player_accounts WHERE email = $1 FOR UPDATE`, linkOwnerMail)
	require.NoError(t, err)

	// Act
	ban := p.goBan(t)
	status, early := waitBlockedOrDone(t, p.c, 1, ban)
	require.False(t, early, "the ban ended early with %d", status)
	verified := p.verifyEmailChange(t)
	require.NoError(t, tx.Rollback(ctx))
	banned := <-ban

	// Assert
	t.Logf("email change: %d, ban page: %d", verified, banned)
	require.Equal(t, http.StatusSeeOther, banned, "the ban page says that the player is banned")
	assert.NotEqual(t, http.StatusOK, loginStatus(t, p.url, "second-game", otherMailbox, linkClientPW),
		"the admin banned this player, and the player signs in")
}

// Control: an email change that commits before the ban starts.
func TestAccountLink_control_a_ban_after_an_email_change_should_stop_the_player(t *testing.T) {
	p := seedBannedPlayer(t)

	verified := p.verifyEmailChange(t)
	banned := <-p.goBan(t)

	t.Logf("email change: %d, ban page: %d", verified, banned)
	assert.NotEqual(t, http.StatusOK, loginStatus(t, p.url, "second-game", otherMailbox, linkClientPW))
}
