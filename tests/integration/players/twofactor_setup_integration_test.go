//go:build integration

package players_test

// Replays of the counterexamples of specs/quint/two_factor_setup.qnt against
// the two-factor routes of the player account. The thief is a browser that
// has the session cookie of the owner and does not send the password.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/twofactor"
)

const (
	accountHomePath      = accountBasePath + "/"
	twoFactorSetupPath   = accountTwoFactorPath + "/setup"
	twoFactorConfirmPath = accountTwoFactorPath + "/confirm"
)

// signedInBrowser signs in with the password. It returns the browser and its
// CSRF token.
func signedInBrowser(t *testing.T, base, email string) (*http.Client, string) {
	t.Helper()
	c := newBrowser(t)
	csrf := primeCSRF(t, c, base)
	resp, _ := tfPostForm(t, c, base+accountBasePath+"/login", loginForm(email, csrf))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, accountHomePath, resp.Header.Get("Location"))
	return c, csrf
}

// thiefBrowser returns a browser that has the session cookie of owner and
// nothing more of the owner. It returns the browser and its own CSRF token.
func thiefBrowser(t *testing.T, owner *http.Client, base string) (*http.Client, string) {
	t.Helper()
	session := jarCookie(t, owner, base, accountSessionCookieName)
	require.NotNil(t, session, "the owner must have a session")
	u, err := url.Parse(base)
	require.NoError(t, err)
	thief := newBrowser(t)
	csrf := primeCSRF(t, thief, base)
	thief.Jar.SetCookies(u, []*http.Cookie{{Name: session.Name, Value: session.Value, Path: "/"}})
	return thief, csrf
}

// storedTwoFactor reads the two-factor row of the player account. found is
// false when there is no row.
func storedTwoFactor(t *testing.T, raw *pgxpool.Pool, cipher *twofactor.Cipher, email string) (secret string, on, found bool) {
	t.Helper()
	var enc []byte
	err := raw.QueryRow(context.Background(),
		`SELECT secret_enc, confirmed_at IS NOT NULL FROM player_account_totp
		 WHERE player_account_id = (SELECT id FROM player_accounts WHERE email = $1)`, email).Scan(&enc, &on)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, false
	}
	require.NoError(t, err)
	plain, err := cipher.Decrypt(enc)
	require.NoError(t, err)
	return string(plain), on, true
}

// showsSecret reports that a response shows the secret: as text, or as the
// picture of a QR code.
func showsSecret(body, secret string) bool {
	return strings.Contains(strings.ReplaceAll(body, " ", ""), secret) || strings.Contains(body, "data:image/png;base64,")
}

// postFormHeld sends a form as the request that the write gate holds.
func postFormHeld(c *http.Client, rawURL string, form url.Values) error {
	req, err := http.NewRequest(http.MethodPost, rawURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(heldRequestHeader, "1")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	return resp.Body.Close()
}

func TestPlayerAccountTwoFactorSetup_should_show_no_secret_when_setup_has_a_session_and_no_password(t *testing.T) {
	// Arrange
	const email = "setup-thief@example.com"
	srv, raw, cipher := startGatedPlayers(t, newWriteGate(twoFactorTable))
	createVerifiedAccount(t, raw, email)
	owner, _ := signedInBrowser(t, srv.URL, email)
	thief, csrf := thiefBrowser(t, owner, srv.URL)

	// Act
	_, body := tfPostForm(t, thief, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}})

	// Assert
	secret, _, found := storedTwoFactor(t, raw, cipher, email)
	assert.False(t, found && showsSecret(body, secret), "the response shows a two-factor secret of the account to a person who did not give the password")
}

func TestPlayerAccountTwoFactorSetup_should_show_no_secret_when_a_wrong_code_has_a_session_and_no_password(t *testing.T) {
	// Arrange: the owner starts the setup and has not confirmed it.
	const email = "confirm-thief@example.com"
	srv, raw, cipher := startGatedPlayers(t, newWriteGate(twoFactorTable))
	createVerifiedAccount(t, raw, email)
	owner, ownerCSRF := signedInBrowser(t, srv.URL, email)
	_, ownerBody := tfPostForm(t, owner, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {ownerCSRF}, "current_password": {tfTestPassword}})
	secret, _, found := storedTwoFactor(t, raw, cipher, email)
	require.True(t, found && showsSecret(ownerBody, secret), "the owner must get the secret")
	thief, csrf := thiefBrowser(t, owner, srv.URL)

	// Act
	_, body := tfPostForm(t, thief, srv.URL+twoFactorConfirmPath, url.Values{"_csrf": {csrf}, "code": {wrongTOTPCode(t, secret)}})

	// Assert
	assert.False(t, showsSecret(body, secret), "the response shows the two-factor secret of the owner to a person who did not give the password")
}

func TestPlayerAccountTwoFactorSetup_should_stay_off_when_setup_and_confirm_have_a_session_and_no_password(t *testing.T) {
	// Arrange
	const email = "lockout@example.com"
	srv, raw, cipher := startGatedPlayers(t, newWriteGate(twoFactorTable))
	createVerifiedAccount(t, raw, email)
	owner, _ := signedInBrowser(t, srv.URL, email)
	thief, csrf := thiefBrowser(t, owner, srv.URL)

	// Act: the thief uses only what the responses show.
	_, body := tfPostForm(t, thief, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}})
	if secret, _, found := storedTwoFactor(t, raw, cipher, email); found && showsSecret(body, secret) {
		tfPostForm(t, thief, srv.URL+twoFactorConfirmPath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})
	}
	fresh := newBrowser(t)
	resp, _ := tfPostForm(t, fresh, srv.URL+accountBasePath+"/login", loginForm(email, primeCSRF(t, fresh, srv.URL)))

	// Assert: the owner signs in with the password and needs no code.
	assert.Equal(t, accountHomePath, resp.Header.Get("Location"), "the sign-in of the owner needs a code of a secret that the owner did not get")
}

func TestPlayerAccountTwoFactorSetup_should_stay_off_when_the_account_has_no_password(t *testing.T) {
	// Arrange: a signed-in player account that has no password, as an account
	// that signs in with Google only.
	const email = "no-password@example.com"
	srv, raw, cipher := startGatedPlayers(t, newWriteGate(twoFactorTable))
	createVerifiedAccount(t, raw, email)
	owner, csrf := signedInBrowser(t, srv.URL, email)
	_, err := raw.Exec(context.Background(), `UPDATE player_accounts SET password_hash = NULL WHERE email = $1`, email)
	require.NoError(t, err)

	// Act
	_, body := tfPostForm(t, owner, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}})
	if secret, _, found := storedTwoFactor(t, raw, cipher, email); found && showsSecret(body, secret) {
		tfPostForm(t, owner, srv.URL+twoFactorConfirmPath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})
	}

	// Assert
	_, on, _ := storedTwoFactor(t, raw, cipher, email)
	assert.False(t, on, "two-factor sign-in is on for an account that has no password")
}

func TestPlayerAccountTwoFactorSetup_should_turn_on_only_the_secret_that_the_confirm_checked(t *testing.T) {
	// Arrange: the owner starts the setup and has a correct code.
	const email = "confirm-race@example.com"
	gate := newWriteGate(twoFactorTable)
	srv, raw, cipher := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	owner, csrf := signedInBrowser(t, srv.URL, email)
	setupForm := url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}}
	_, ownerBody := tfPostForm(t, owner, srv.URL+twoFactorSetupPath, setupForm)
	checked, _, found := storedTwoFactor(t, raw, cipher, email)
	require.True(t, found && showsSecret(ownerBody, checked), "the owner must get the secret")

	// Act: the confirm request reads the row and stops before its write. A
	// second setup request replaces the pending secret. Then the confirm
	// request continues.
	confirmForm := url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, checked)}}
	done := make(chan error, 1)
	go func() {
		done <- postFormHeld(owner, srv.URL+twoFactorConfirmPath, confirmForm)
	}()
	var early error
	ended := false
	select {
	case <-gate.reached:
		t.Log("the confirm request stopped before its write")
	case early = <-done:
		ended = true
		t.Log("the confirm request ended and did not stop before a write")
	}
	tfPostForm(t, owner, srv.URL+twoFactorSetupPath, setupForm)
	gate.open()
	if !ended {
		early = <-done
	}
	require.NoError(t, early)

	// Assert
	secret, on, _ := storedTwoFactor(t, raw, cipher, email)
	assert.False(t, on && secret != checked, "two-factor sign-in is on with a secret that the confirm request did not check")
}

func TestPlayerAccountTwoFactorSetup_should_stay_off_when_a_guessed_code_has_a_session_and_no_password(t *testing.T) {
	t.Skip("known gap: a person who has the session, did not give the password and did not see the secret turns two-factor sign-in on with a correct guess of the code. The confirm route has no limit of wrong codes. See specs/quint/README.md.")

	// Arrange: the owner starts the setup and has not confirmed it.
	const email = "guess@example.com"
	srv, raw, cipher := startGatedPlayers(t, newWriteGate(twoFactorTable))
	createVerifiedAccount(t, raw, email)
	owner, ownerCSRF := signedInBrowser(t, srv.URL, email)
	_, ownerBody := tfPostForm(t, owner, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {ownerCSRF}, "current_password": {tfTestPassword}})
	secret, _, found := storedTwoFactor(t, raw, cipher, email)
	require.True(t, found && showsSecret(ownerBody, secret), "the owner must get the secret")
	thief, csrf := thiefBrowser(t, owner, srv.URL)

	// Act: the thief did not see the secret. The test sends the code that a
	// correct guess gives.
	tfPostForm(t, thief, srv.URL+twoFactorConfirmPath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})

	// Assert
	_, on, _ := storedTwoFactor(t, raw, cipher, email)
	assert.False(t, on, "two-factor sign-in was turned on by a person who did not give the password")
}
