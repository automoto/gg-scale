//go:build integration

// e2e:bucket a

package players_test

// The owner unlinks the provider account of another person. The sessions
// that this person made with it must end too.

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
)

const ownerEmail = "owner@example.com"

// unlinkSite is a site where the Google account "g-other" of another
// person is linked to the account of the owner, and the owner has reset the
// password after that.
func unlinkSite(t *testing.T, gate *writeGate) ssoSite {
	t.Helper()
	_, raw := startPlayersDB(t)
	cfg := raw.Config()
	cfg.ConnConfig.Tracer = gate
	gated, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(gated.Close)
	s := ssoSiteOn(t, db.NewPool(gated), raw, nil, false)
	t.Cleanup(gate.open)
	createVerifiedAccount(t, raw, ownerEmail)
	s.addConnection(t, ownerEmail, "google", "g-other")
	s.setGoogleUser("g-other", "other@example.net", true)
	resetPassword(t, raw, s.url, ownerEmail)
	return s
}

func ownerUnlinks(t *testing.T, s ssoSite) {
	t.Helper()
	owner := newBrowser(t)
	csrf := primeCSRF(t, owner, s.url)
	resp, _ := tfPostForm(t, owner, s.url+accountBasePath+"/login",
		url.Values{"email": {ownerEmail}, "password": {newTestPassword}, "_csrf": {csrf}})
	require.Equal(t, accountHomePath, resp.Header.Get("Location"))
	resp, _ = tfPostForm(t, owner, s.url+ssoPath+"/google/unlink",
		url.Values{"_csrf": {csrf}, "current_password": {newTestPassword}})
	require.Equal(t, accountHomePath+"?flash=sso_unlinked", resp.Header.Get("Location"))
}

func opensOwnerAccount(t *testing.T, s ssoSite, c *http.Client) bool {
	t.Helper()
	resp, body := browserGet(t, c, s.url+accountHomePath)
	return resp.StatusCode == http.StatusOK && strings.Contains(body, ownerEmail)
}

func TestUnlink_should_end_the_session_that_the_unlinked_provider_made(t *testing.T) {
	s := unlinkSite(t, newQueryGate("no query"))
	other := newBrowser(t)
	s.signIn(t, other)
	require.True(t, opensOwnerAccount(t, s, other), "the linked provider must sign in")

	ownerUnlinks(t, s)

	assert.False(t, opensOwnerAccount(t, s, other), "the session of the unlinked provider still opens the account")
}

func TestUnlink_should_give_no_session_to_a_provider_sign_in_that_is_open_during_the_unlink(t *testing.T) {
	gate := newQueryGate("name: CreatePlayerAccountSession")
	s := unlinkSite(t, gate)
	other := newBrowser(t)
	csrf := primeCSRF(t, other, s.url)
	resp, _ := tfPostForm(t, other, s.url+ssoPath+"/google/start", url.Values{"_csrf": {csrf}})
	resp, _ = browserGet(t, other, resp.Header.Get("Location"))
	req, err := http.NewRequest(http.MethodGet, resp.Header.Get("Location"), nil)
	require.NoError(t, err)
	req.Header.Set(heldRequestHeader, "1")
	done := make(chan error, 1)
	go func() {
		resp, err := other.Do(req)
		if err == nil {
			err = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-gate.reached:
	case <-time.After(gateLimit):
		require.FailNow(t, "the sign-in did not reach its session insert")
	}

	ownerUnlinks(t, s)
	gate.open()
	require.NoError(t, <-done)

	assert.False(t, opensOwnerAccount(t, s, other), "a sign-in with the unlinked provider opens the account")
}

func TestUnlink_should_delete_the_trusted_devices(t *testing.T) {
	s := unlinkSite(t, newQueryGate("no query"))
	_, err := s.raw.Exec(context.Background(), `
INSERT INTO player_account_trusted_devices (player_account_id, token_hash, expires_at)
SELECT id, sha256('device'), now() + interval '1 day' FROM player_accounts`)
	require.NoError(t, err)

	ownerUnlinks(t, s)

	var devices int
	require.NoError(t, s.raw.QueryRow(context.Background(), `SELECT count(*) FROM player_account_trusted_devices`).Scan(&devices))
	assert.Zero(t, devices)
}

// Control: a sign-in that starts after the unlink does not open the account.
func TestUnlink_control_should_not_open_the_account_when_the_sign_in_starts_after_the_unlink(t *testing.T) {
	s := unlinkSite(t, newQueryGate("no query"))

	ownerUnlinks(t, s)
	other := newBrowser(t)
	s.signIn(t, other)

	assert.False(t, opensOwnerAccount(t, s, other))
}

// Control: a password reset ends the session of the linked provider.
func TestUnlink_control_should_end_the_session_of_the_provider_at_a_password_reset(t *testing.T) {
	s := unlinkSite(t, newQueryGate("no query"))
	other := newBrowser(t)
	s.signIn(t, other)
	require.True(t, opensOwnerAccount(t, s, other))

	_, err := s.raw.Exec(context.Background(), `DELETE FROM player_account_password_resets`)
	require.NoError(t, err)
	resetPassword(t, s.raw, s.url, ownerEmail)

	assert.False(t, opensOwnerAccount(t, s, other))
}
