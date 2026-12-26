//go:build integration

package players_test

// Old credentials of a player account against a password reset and the start
// of two-factor sign-in.

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/twofactor"
)

const newTestPassword = "new-player-password-2"

func opensAccountHome(t *testing.T, c *http.Client, base string) bool {
	t.Helper()
	resp, err := c.Get(base + accountHomePath)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode == http.StatusOK
}

func resetPassword(t *testing.T, raw *pgxpool.Pool, base, email string) {
	t.Helper()
	const token = "reset-token-of-the-owner"
	hash := sha256.Sum256([]byte(token))
	_, err := raw.Exec(context.Background(),
		`INSERT INTO player_account_password_resets (player_account_id, token_hash, expires_at)
		 SELECT id, $2, now() + interval '1 hour' FROM player_accounts WHERE email = $1`, email, hash[:])
	require.NoError(t, err)
	c := newBrowser(t)
	resp, body := tfPostForm(t, c, base+accountBasePath+"/reset-password",
		url.Values{"_csrf": {primeCSRF(t, c, base)}, "token": {token}, "password": {newTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
}

func confirmTwoFactor(t *testing.T, raw *pgxpool.Pool, cipher *twofactor.Cipher, base, email string, owner *http.Client, csrf string) {
	t.Helper()
	startTwoFactorSetup(t, owner, base, csrf)
	secret, _, found := storedTwoFactor(t, raw, cipher, email)
	require.True(t, found)
	resp, body := tfPostForm(t, owner, base+twoFactorConfirmPath,
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
}

// No race: the two-factor step of a sign-in with the old password.
func TestPlayerAccountTwoFactor_should_refuse_the_pending_cookie_of_the_old_password(t *testing.T) {
	// Arrange
	const email = "pending@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, email)
	attacker, csrf := challengeBrowser(t, srv.URL, email)

	// Act
	resetPassword(t, raw, srv.URL, email)
	tfPostForm(t, attacker, srv.URL+accountChallengePath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})

	// Assert
	assert.False(t, opensAccountHome(t, attacker, srv.URL),
		"the first step with the old password gives a session after the reset")
}

// Control: a session from before the reset is dead.
func TestPlayerAccountTwoFactor_control_should_end_a_session_that_is_older_than_the_reset(t *testing.T) {
	const email = "pending@example.com"
	srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	attacker, _ := signedInBrowser(t, srv.URL, email)
	require.True(t, opensAccountHome(t, attacker, srv.URL))

	resetPassword(t, raw, srv.URL, email)

	assert.False(t, opensAccountHome(t, attacker, srv.URL))
}

// Control: the sign-in stores the epoch that it read
// with the hash, so the race of the control panel gives no session here.
func TestPlayerAccountSignIn_control_should_have_no_session_when_a_reset_runs_before_the_session_insert(t *testing.T) {
	const email = "race@example.com"
	gate := newQueryGate("name: CreatePlayerAccountSession")
	srv, raw, _ := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	attacker := newBrowser(t)
	csrf := primeCSRF(t, attacker, srv.URL)

	done := make(chan error, 1)
	go func() { done <- postFormHeld(attacker, srv.URL+accountBasePath+"/login", loginForm(email, csrf)) }()
	<-gate.reached
	resetPassword(t, raw, srv.URL, email)
	gate.open()
	require.NoError(t, <-done)

	assert.False(t, opensAccountHome(t, attacker, srv.URL))
}

// The sign-in read "two-factor is off" and has not made its session.
func TestPlayerAccountSignIn_should_have_no_session_when_two_factor_starts_after_the_two_factor_read(t *testing.T) {
	// Arrange
	const email = "enable@example.com"
	gate := newQueryGate("name: CreatePlayerAccountSession")
	srv, raw, cipher := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	owner, ownerCSRF := signedInBrowser(t, srv.URL, email)
	attacker := newBrowser(t)
	csrf := primeCSRF(t, attacker, srv.URL)

	// Act
	done := make(chan error, 1)
	go func() { done <- postFormHeld(attacker, srv.URL+accountBasePath+"/login", loginForm(email, csrf)) }()
	<-gate.reached
	confirmTwoFactor(t, raw, cipher, srv.URL, email, owner, ownerCSRF)
	gate.open()
	require.NoError(t, <-done)

	// Assert
	assert.False(t, opensAccountHome(t, attacker, srv.URL),
		"a session with no second factor works after two-factor sign-in was turned on")
}

// Control: the confirm ends the other sessions that exist.
func TestPlayerAccountSignIn_control_should_end_other_sessions_when_two_factor_starts(t *testing.T) {
	const email = "enable@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	owner, ownerCSRF := signedInBrowser(t, srv.URL, email)
	attacker, _ := signedInBrowser(t, srv.URL, email)

	confirmTwoFactor(t, raw, cipher, srv.URL, email, owner, ownerCSRF)

	assert.False(t, opensAccountHome(t, attacker, srv.URL))
}

func trustedDevices(t *testing.T, raw *pgxpool.Pool) int {
	t.Helper()
	var n int
	require.NoError(t, raw.QueryRow(context.Background(), `SELECT count(*) FROM player_account_trusted_devices`).Scan(&n))
	return n
}

// The code passed and the device is not stored yet.
func TestPlayerAccountTwoFactor_should_have_no_trusted_device_when_a_reset_runs_before_the_device_insert(t *testing.T) {
	const email = "device@example.com"
	gate := newQueryGate("name: CreatePlayerAccountTrustedDevice")
	srv, raw, cipher := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, email)
	attacker, csrf := challengeBrowser(t, srv.URL, email)

	done := make(chan error, 1)
	go func() {
		done <- postFormHeld(attacker, srv.URL+accountChallengePath,
			url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}, "trust_device": {"1"}})
	}()
	<-gate.reached
	resetPassword(t, raw, srv.URL, email)
	gate.open()
	require.NoError(t, <-done)

	assert.Equal(t, 0, trustedDevices(t, raw), "a device that was trusted with the old password is valid after the reset")
}

// Control: the reset deletes a device that exists.
func TestPlayerAccountTwoFactor_control_should_delete_a_trusted_device_that_is_older_than_the_reset(t *testing.T) {
	const email = "device@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, email)
	attacker, csrf := challengeBrowser(t, srv.URL, email)
	tfPostForm(t, attacker, srv.URL+accountChallengePath,
		url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}, "trust_device": {"1"}})
	require.Equal(t, 1, trustedDevices(t, raw))

	resetPassword(t, raw, srv.URL, email)

	assert.Equal(t, 0, trustedDevices(t, raw))
}

// confirmAroundReset runs a confirm by a person with the old password and a
// reset by the owner. It returns whether two-factor sign-in is on at the end.
func confirmAroundReset(t *testing.T, during bool) bool {
	t.Helper()
	const email = "confirm-after-reset@example.com"
	gate := newQueryGate("name: ConfirmPlayerAccountTOTP")
	srv, raw, cipher := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	attacker, csrf := signedInBrowser(t, srv.URL, email)
	startTwoFactorSetup(t, attacker, srv.URL, csrf)
	secret, _, found := storedTwoFactor(t, raw, cipher, email)
	require.True(t, found)
	form := url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}}
	if during {
		done := make(chan error, 1)
		go func() { done <- postFormHeld(attacker, srv.URL+twoFactorConfirmPath, form) }()
		<-gate.reached
		resetPassword(t, raw, srv.URL, email)
		gate.open()
		require.NoError(t, <-done)
	} else {
		resetPassword(t, raw, srv.URL, email)
		tfPostForm(t, attacker, srv.URL+twoFactorConfirmPath, form)
	}
	_, on, _ := storedTwoFactor(t, raw, cipher, email)
	return on
}

func TestPlayerAccountTwoFactorSetup_should_stay_off_when_the_password_is_reset_before_the_confirm_write(t *testing.T) {
	assert.False(t, confirmAroundReset(t, true), "two-factor sign-in is on with a secret of the attacker after the reset")
}

func TestPlayerAccountTwoFactorSetup_control_should_stay_off_when_the_confirm_starts_after_the_reset(t *testing.T) {
	assert.False(t, confirmAroundReset(t, false))
}
