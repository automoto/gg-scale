//go:build integration

// e2e:bucket a

package players_test

// Two-factor writes and two-factor attempts of a person who has the old
// password, against a disable and a reset.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// slowForm sends the headers of a form post and waits until the handler reads
// the body. The returned function sends the body and returns the status.
func slowForm(t *testing.T, c *http.Client, rawURL, csrf string, form url.Values) func() int {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	reading := make(chan struct{})
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { close(reading) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, pr)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Expect", "100-continue")
	slow := *c
	slow.Transport = &http.Transport{ExpectContinueTimeout: 20 * time.Second}
	status := make(chan int, 1)
	go func() {
		resp, err := slow.Do(req)
		if err != nil {
			status <- 0
			return
		}
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	select {
	case <-reading:
	case code := <-status:
		require.FailNow(t, "the request ended before its body was read", "status %d", code)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the handler does not read the body")
	}
	return func() int {
		_, _ = io.WriteString(pw, form.Encode())
		_ = pw.Close()
		return <-status
	}
}

// disableAccount and enableAccount run the queries of the platform admin
// page, in the same order.
func disableAccount(t *testing.T, raw *pgxpool.Pool, email string) {
	t.Helper()
	ctx := context.Background()
	q := sqlcgen.New(raw)
	id, err := q.FindVerifiedAccountIDByEmail(ctx, email)
	require.NoError(t, err)
	require.NoError(t, q.SetPlayerAccountDisabled(ctx, id))
	require.NoError(t, q.RevokeAllPlayerAccountSessions(ctx, id))
}

func enableAccount(t *testing.T, raw *pgxpool.Pool, email string) {
	t.Helper()
	ctx := context.Background()
	q := sqlcgen.New(raw)
	id, err := q.FindVerifiedAccountIDByEmail(ctx, email)
	require.NoError(t, err)
	require.NoError(t, q.SetPlayerAccountEnabled(ctx, id))
}

func signInTarget(t *testing.T, base, email, password string) string {
	t.Helper()
	c := newBrowser(t)
	form := url.Values{"email": {email}, "password": {password}, "_csrf": {primeCSRF(t, c, base)}}
	resp, _ := tfPostForm(t, c, base+accountBasePath+"/login", form)
	return resp.Header.Get("Location")
}

func TestPlayerAccountTwoFactorSetup_should_stay_off_when_a_disable_runs_while_the_confirm_body_arrives(t *testing.T) {
	// Arrange
	const email = "confirm-after-disable@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	other, csrf := signedInBrowser(t, srv.URL, email)
	startTwoFactorSetup(t, other, srv.URL, csrf)
	secret, _, found := storedTwoFactor(t, raw, cipher, email)
	require.True(t, found)

	// Act
	finish := slowForm(t, other, srv.URL+twoFactorConfirmPath, csrf,
		url.Values{"current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	disableAccount(t, raw, email)
	t.Logf("confirm after the disable: %d", finish())
	enableAccount(t, raw, email)

	// Assert
	assert.Equal(t, accountHomePath, signInTarget(t, srv.URL, email, tfTestPassword),
		"the owner needs a code of a secret that was confirmed after the disable")
}

// Control: a confirm that starts after the disable is refused.
func TestPlayerAccountTwoFactorSetup_control_should_stay_off_when_the_confirm_starts_after_the_disable(t *testing.T) {
	const email = "confirm-after-disable@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	other, csrf := signedInBrowser(t, srv.URL, email)
	startTwoFactorSetup(t, other, srv.URL, csrf)
	secret, _, _ := storedTwoFactor(t, raw, cipher, email)

	disableAccount(t, raw, email)
	tfPostForm(t, other, srv.URL+twoFactorConfirmPath,
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	enableAccount(t, raw, email)

	assert.Equal(t, accountHomePath, signInTarget(t, srv.URL, email, tfTestPassword))
}

func TestPlayerAccountTwoFactor_should_stay_on_when_a_reset_runs_before_the_disable_write(t *testing.T) {
	// Arrange
	const email = "late-write@example.com"
	gate := newGuardGate("name: SetPlayerAccountTOTPLastUsedStep")
	srv, raw, cipher := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	other, csrf := signedInBrowser(t, srv.URL, email)
	secret := enrollTwoFactor(t, raw, cipher, email)

	// Act
	done := make(chan error, 1)
	go func() {
		done <- postFormHeld(other, srv.URL+accountTwoFactorPath+"/disable",
			url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	}()
	<-gate.reached
	resetPassword(t, raw, srv.URL, email)
	gate.open()
	require.NoError(t, <-done)

	// Assert
	_, on, _ := storedTwoFactor(t, raw, cipher, email)
	assert.True(t, on, "the old password turned two-factor off after the reset")
}

// Control: a disable that starts after the reset is refused.
func TestPlayerAccountTwoFactor_control_should_stay_on_when_the_disable_starts_after_the_reset(t *testing.T) {
	const email = "late-write@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	other, csrf := signedInBrowser(t, srv.URL, email)
	secret := enrollTwoFactor(t, raw, cipher, email)

	resetPassword(t, raw, srv.URL, email)
	tfPostForm(t, other, srv.URL+accountTwoFactorPath+"/disable",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})

	_, on, _ := storedTwoFactor(t, raw, cipher, email)
	assert.True(t, on)
}

func ownerPassesTwoFactor(t *testing.T, raw *pgxpool.Pool, base, email, secret string) int {
	t.Helper()
	owner := newBrowser(t)
	csrf := primeCSRF(t, owner, base)
	resp, _ := tfPostForm(t, owner, base+accountBasePath+"/login",
		url.Values{"email": {email}, "password": {newTestPassword}, "_csrf": {csrf}})
	require.Equal(t, accountChallengePath, resp.Header.Get("Location"))
	resetAccountTOTPStep(t, raw, email)
	status, err := postCode(owner, base, csrf, totpNow(t, secret), false)
	require.NoError(t, err)
	return status
}

// No race: the pending cookie of the old password, after the reset.
func TestPlayerAccountTwoFactor_should_let_the_owner_in_when_an_old_pending_cookie_sends_wrong_codes_after_the_reset(t *testing.T) {
	const email = "old-cookie@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, email)
	other, csrf := challengeBrowser(t, srv.URL, email)

	resetPassword(t, raw, srv.URL, email)
	for range twofactor.MaxAttempts {
		_, err := postCode(other, srv.URL, csrf, wrongTOTPCode(t, secret), false)
		require.NoError(t, err)
	}

	assert.Equal(t, http.StatusSeeOther, ownerPassesTwoFactor(t, raw, srv.URL, email, secret),
		"the old password still locks the owner out after the reset")
}

// Control: a person with only the old password and no old cookie.
func TestPlayerAccountTwoFactor_control_should_let_the_owner_in_when_the_old_password_has_no_pending_cookie(t *testing.T) {
	const email = "old-cookie@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, email)

	resetPassword(t, raw, srv.URL, email)
	other := newBrowser(t)
	csrf := primeCSRF(t, other, srv.URL)
	resp, _ := tfPostForm(t, other, srv.URL+accountBasePath+"/login", loginForm(email, csrf))
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	for range twofactor.MaxAttempts {
		_, err := postCode(other, srv.URL, csrf, wrongTOTPCode(t, secret), false)
		require.NoError(t, err)
	}

	assert.Equal(t, http.StatusSeeOther, ownerPassesTwoFactor(t, raw, srv.URL, email, secret))
}

// A database error is not an ended sign-in: the person keeps the first step.
func TestPlayerAccountTwoFactor_should_answer_500_when_the_database_fails_before_the_code(t *testing.T) {
	const email = "outage@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, email)
	c, csrf := challengeBrowser(t, srv.URL, email)
	_, err := raw.Exec(context.Background(), `ALTER TABLE player_accounts RENAME TO player_accounts_away`)
	require.NoError(t, err)

	resp, _ := tfPostForm(t, c, srv.URL+accountChallengePath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Empty(t, resp.Header.Values("Set-Cookie"), "the cookie of the first step must stay")
}
