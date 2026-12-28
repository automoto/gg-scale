//go:build integration

// e2e:bucket a

package players_test

// The session check of each transaction can wait for the account row. It must
// then read the session row after the wait. These tests commit a change of the
// session while the check waits.

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// redirect sends a request and returns the status and the Location.
func redirect(c *http.Client, method, rawURL string, form url.Values, hold bool) (string, error) {
	req, err := http.NewRequest(method, rawURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if hold {
		req.Header.Set(heldRequestHeader, "1")
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Status + " " + resp.Header.Get("Location"), resp.Body.Close()
}

type redirectAnswer struct {
	answer string
	err    error
}

func async(c *http.Client, method, rawURL string, form url.Values, hold bool) <-chan redirectAnswer {
	done := make(chan redirectAnswer, 1)
	go func() {
		answer, err := redirect(c, method, rawURL, form, hold)
		done <- redirectAnswer{answer, err}
	}()
	return done
}

func waitReached(t *testing.T, gate *writeGate) {
	t.Helper()
	select {
	case <-gate.reached:
	case <-time.After(gateLimit):
		require.FailNow(t, "the marked request did not reach its gate")
	}
}

// waitForRowLock returns when a database session waits for a lock.
func waitForRowLock(t *testing.T, raw *pgxpool.Pool) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := raw.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		return err == nil && n > 0
	}, 8*time.Second, 10*time.Millisecond, "no request waits for the account row")
}

// secondRequest tells when, and on which server, the second request starts.
type secondRequest int

const (
	afterTheFirst secondRequest = iota
	duringOnTheSameServer
	duringOnAnotherServer
)

func confirmTwice(t *testing.T, when secondRequest) string {
	t.Helper()
	const email = "double@example.com"
	// The last write of the confirm: its transaction holds the account row.
	gate := newQueryGate("name: RevokeOtherPlayerAccountSessions")
	srv, raw, cipher := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	owner, csrf := signedInBrowser(t, srv.URL, email)
	startTwoFactorSetup(t, owner, srv.URL, csrf)
	secret, _, found := storedTwoFactor(t, raw, cipher, email)
	require.True(t, found)
	form := url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}}
	confirmURL := srv.URL + twoFactorConfirmPath
	other := newPlayersServer(t, raw, cipher)

	first := async(owner, http.MethodPost, confirmURL, form, true)
	waitReached(t, gate)
	var second redirectAnswer
	switch when {
	case duringOnTheSameServer:
		// It waits in the server, so no database session shows the wait.
		pending := async(owner, http.MethodPost, confirmURL, form, false)
		time.Sleep(300 * time.Millisecond)
		gate.open()
		second = <-pending
	case duringOnAnotherServer:
		pending := async(owner, http.MethodPost, other.URL+twoFactorConfirmPath, form, false)
		waitForRowLock(t, raw)
		gate.open()
		second = <-pending
	}
	gate.open()
	firstAnswer := <-first
	require.NoError(t, firstAnswer.err)
	require.Equal(t, "200 OK ", firstAnswer.answer)
	if when == afterTheFirst {
		second = <-async(owner, http.MethodPost, confirmURL, form, false)
	}
	require.NoError(t, second.err)
	require.True(t, opensAccountHome(t, owner, srv.URL), "the session of the owner is live")
	return second.answer
}

func TestGuard_should_not_send_a_signed_in_owner_to_the_sign_in_page_when_the_confirm_is_sent_twice(t *testing.T) {
	for name, when := range map[string]secondRequest{
		"same server":    duringOnTheSameServer,
		"another server": duringOnAnotherServer,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, "200 OK ", confirmTwice(t, when))
		})
	}
}

// Control: the second confirm starts after the first one ended.
func TestGuard_control_should_show_the_two_factor_page_when_the_confirm_is_sent_again(t *testing.T) {
	assert.Equal(t, "200 OK ", confirmTwice(t, afterTheFirst))
}

// linksAroundTurnOff: another person has a session and the password, and is
// at the provider for a link. The owner turns two-factor off, which revokes
// the other sessions. It returns the number of links after both.
func linksAroundTurnOff(t *testing.T, when secondRequest) int {
	t.Helper()
	const email = "turn-off@example.com"
	_, raw := startPlayersDB(t)
	gate := newQueryGate("name: RevokeOtherPlayerAccountSessions")
	cfg := raw.Config()
	cfg.ConnConfig.Tracer = gate
	gated, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(gated.Close)
	s := ssoSiteOn(t, db.NewPool(gated), raw, nil, false)
	t.Cleanup(gate.open)
	createVerifiedAccount(t, raw, email)
	other, otherCSRF := s.passwordSession(t, email)
	owner, ownerCSRF := s.passwordSession(t, email)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	secret := enrollTwoFactor(t, raw, cipher, email)
	s.setGoogleUser("g-other", "other@example.net", true)
	resp, _ := tfPostForm(t, other, s.url+ssoPath+"/google/link", url.Values{"_csrf": {otherCSRF}, "current_password": {tfTestPassword}})
	resp, _ = browserGet(t, other, resp.Header.Get("Location"))
	callback := resp.Header.Get("Location")

	turnOffURL := s.url
	if when == duringOnAnotherServer {
		turnOffURL = newPlayersServer(t, gated, cipher).URL
	}
	turnOff := async(owner, http.MethodPost, turnOffURL+accountTwoFactorPath+"/disable",
		url.Values{"_csrf": {ownerCSRF}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}}, true)
	waitReached(t, gate)
	var link redirectAnswer
	if when != afterTheFirst {
		pending := async(other, http.MethodGet, callback, nil, false)
		if when == duringOnAnotherServer {
			waitForRowLock(t, raw)
		} else {
			// It waits in the server, so no database session shows the wait.
			time.Sleep(300 * time.Millisecond)
		}
		gate.open()
		link = <-pending
	}
	gate.open()
	done := <-turnOff
	require.NoError(t, done.err)
	require.Equal(t, "200 OK ", done.answer)
	if when == afterTheFirst {
		link = <-async(other, http.MethodGet, callback, nil, false)
	}
	require.NoError(t, link.err)
	t.Logf("answer of the link: %s", link.answer)
	require.False(t, opensAccountHome(t, other, s.url), "the session of the other person was revoked")
	return s.connections(t, email)
}

func TestGuard_should_refuse_a_link_when_the_session_is_revoked_while_the_check_waits(t *testing.T) {
	for name, when := range map[string]secondRequest{
		"same server":    duringOnTheSameServer,
		"another server": duringOnAnotherServer,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, 0, linksAroundTurnOff(t, when), "a revoked session linked a provider")
		})
	}
}

// Control: the callback arrives after the turn-off.
func TestGuard_control_should_refuse_a_link_after_the_session_was_revoked(t *testing.T) {
	assert.Equal(t, 0, linksAroundTurnOff(t, afterTheFirst))
}
