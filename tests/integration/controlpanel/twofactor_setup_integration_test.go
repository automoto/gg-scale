//go:build integration

// e2e:bucket a

package controlpanel_test

// Replays of the counterexamples of specs/quint/two_factor_setup.qnt against
// the two-factor routes of the control panel. The thief is a browser that has
// the session cookie of the owner and does not send the password.

import (
	"context"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/twofactor"
)

const (
	accountPagePath      = pathControlPanel + "/account/password"
	twoFactorSetupPath   = pathControlPanel + "/account/2fa/setup"
	twoFactorConfirmPath = pathControlPanel + "/account/2fa/confirm"
)

// signedInBrowser signs in with the password and returns the browser.
func signedInBrowser(t *testing.T, base, email string) *http.Client {
	t.Helper()
	c := newBrowser(t)
	resp, _ := tfPostForm(t, c, base+tfLoginPath, loginForm(email))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, pathControlPanel, resp.Header.Get("Location"))
	return c
}

// thiefBrowser returns a browser that has the session cookie of owner and
// nothing more.
func thiefBrowser(t *testing.T, owner *http.Client, base string) *http.Client {
	t.Helper()
	session := jarCookie(t, owner, base, sessionCookieName)
	require.NotNil(t, session, "the owner must have a session")
	u, err := url.Parse(base)
	require.NoError(t, err)
	thief := newBrowser(t)
	thief.Jar.SetCookies(u, []*http.Cookie{{Name: session.Name, Value: session.Value, Path: "/"}})
	return thief
}

// pageCSRF reads the CSRF token from the account page. A person who has only
// the session can do this.
func pageCSRF(t *testing.T, c *http.Client, base string) string {
	t.Helper()
	resp, err := c.Get(base + accountPagePath)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode, "the session must open the account page")
	m := regexp.MustCompile(`name="_csrf" value="([^"]+)"`).FindStringSubmatch(string(body))
	require.Len(t, m, 2, "the account page must have a CSRF token")
	return html.UnescapeString(m[1])
}

// storedTwoFactor reads the two-factor row of the user. found is false when
// there is no row.
func storedTwoFactor(t *testing.T, raw *pgxpool.Pool, cipher *twofactor.Cipher, userID int64) (secret string, on, found bool) {
	t.Helper()
	var enc []byte
	err := raw.QueryRow(context.Background(),
		`SELECT secret_enc, confirmed_at IS NOT NULL FROM control_panel_user_totp WHERE control_panel_user_id = $1`,
		userID).Scan(&enc, &on)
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

func TestControlPanelTwoFactorSetup_should_show_no_secret_when_setup_has_a_session_and_no_password(t *testing.T) {
	// Arrange
	const email = "setup-thief@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newWriteGate(twoFactorTable))
	userID := createVerifiedUser(t, raw, email)
	thief := thiefBrowser(t, signedInBrowser(t, srv.URL, email), srv.URL)
	csrf := pageCSRF(t, thief, srv.URL)
	require.Equal(t, latestCSRF(t, raw, userID), csrf, "the thief must have the CSRF token of the session")

	// Act
	_, body := tfPostForm(t, thief, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}})

	// Assert
	secret, _, found := storedTwoFactor(t, raw, cipher, userID)
	assert.False(t, found && showsSecret(body, secret), "the response shows a two-factor secret of the account to a person who did not give the password")
}

func TestControlPanelTwoFactorSetup_should_show_no_secret_when_a_wrong_code_has_a_session_and_no_password(t *testing.T) {
	// Arrange: the owner starts the setup and has not confirmed it.
	const email = "confirm-thief@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newWriteGate(twoFactorTable))
	userID := createVerifiedUser(t, raw, email)
	owner := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, owner, srv.URL)
	_, ownerBody := tfPostForm(t, owner, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	secret, _, found := storedTwoFactor(t, raw, cipher, userID)
	require.True(t, found && showsSecret(ownerBody, secret), "the owner must get the secret")
	thief := thiefBrowser(t, owner, srv.URL)

	// Act
	_, body := tfPostForm(t, thief, srv.URL+twoFactorConfirmPath, url.Values{"_csrf": {csrf}, "code": {wrongTOTPCode(t, secret)}})

	// Assert
	assert.False(t, showsSecret(body, secret), "the response shows the two-factor secret of the owner to a person who did not give the password")
}

func TestControlPanelTwoFactorSetup_should_stay_off_when_setup_and_confirm_have_a_session_and_no_password(t *testing.T) {
	// Arrange
	const email = "lockout@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newWriteGate(twoFactorTable))
	userID := createVerifiedUser(t, raw, email)
	thief := thiefBrowser(t, signedInBrowser(t, srv.URL, email), srv.URL)
	csrf := pageCSRF(t, thief, srv.URL)
	require.Equal(t, latestCSRF(t, raw, userID), csrf, "the thief must have the CSRF token of the session")

	// Act: the thief uses only what the responses show.
	_, body := tfPostForm(t, thief, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}})
	if secret, _, found := storedTwoFactor(t, raw, cipher, userID); found && showsSecret(body, secret) {
		tfPostForm(t, thief, srv.URL+twoFactorConfirmPath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})
	}
	resp, _ := tfPostForm(t, newBrowser(t), srv.URL+tfLoginPath, loginForm(email))

	// Assert: the owner signs in with the password and needs no code.
	assert.Equal(t, pathControlPanel, resp.Header.Get("Location"), "the sign-in of the owner needs a code of a secret that the owner did not get")
}

func TestControlPanelTwoFactorSetup_should_stay_off_when_the_account_has_no_password(t *testing.T) {
	// Arrange: a signed-in user whose account has no password, as an account
	// that signs in with Google only.
	const email = "no-password@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newWriteGate(twoFactorTable))
	userID := createVerifiedUser(t, raw, email)
	owner := signedInBrowser(t, srv.URL, email)
	_, err := raw.Exec(context.Background(), `UPDATE control_panel_users SET password_hash = NULL WHERE id = $1`, userID)
	require.NoError(t, err)
	csrf := pageCSRF(t, owner, srv.URL)

	// Act
	_, body := tfPostForm(t, owner, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}})
	if secret, _, found := storedTwoFactor(t, raw, cipher, userID); found && showsSecret(body, secret) {
		tfPostForm(t, owner, srv.URL+twoFactorConfirmPath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})
	}

	// Assert
	_, on, _ := storedTwoFactor(t, raw, cipher, userID)
	assert.False(t, on, "two-factor sign-in is on for an account that has no password")
}

func TestControlPanelTwoFactorSetup_should_turn_on_only_the_secret_that_the_confirm_checked(t *testing.T) {
	// Arrange: the owner starts the setup and has a correct code.
	const email = "confirm-race@example.com"
	gate := newWriteGate(twoFactorTable)
	srv, raw, cipher := startGatedControlPanel(t, gate)
	userID := createVerifiedUser(t, raw, email)
	owner := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, owner, srv.URL)
	setupForm := url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}}
	_, ownerBody := tfPostForm(t, owner, srv.URL+twoFactorSetupPath, setupForm)
	checked, _, found := storedTwoFactor(t, raw, cipher, userID)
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
	secret, on, _ := storedTwoFactor(t, raw, cipher, userID)
	assert.False(t, on && secret != checked, "two-factor sign-in is on with a secret that the confirm request did not check")
}

func TestControlPanelTwoFactorSetup_should_stay_off_when_a_guessed_code_has_a_session_and_no_password(t *testing.T) {
	t.Skip("known gap: a person who has the session, did not give the password and did not see the secret turns two-factor sign-in on with a correct guess of the code. The confirm route has no limit of wrong codes. See specs/quint/README.md.")

	// Arrange: the owner starts the setup and has not confirmed it.
	const email = "guess@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newWriteGate(twoFactorTable))
	userID := createVerifiedUser(t, raw, email)
	owner := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, owner, srv.URL)
	_, ownerBody := tfPostForm(t, owner, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	secret, _, found := storedTwoFactor(t, raw, cipher, userID)
	require.True(t, found && showsSecret(ownerBody, secret), "the owner must get the secret")
	thief := thiefBrowser(t, owner, srv.URL)

	// Act: the thief did not see the secret. The test sends the code that a
	// correct guess gives.
	tfPostForm(t, thief, srv.URL+twoFactorConfirmPath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})

	// Assert
	_, on, _ := storedTwoFactor(t, raw, cipher, userID)
	assert.False(t, on, "two-factor sign-in was turned on by a person who did not give the password")
}
