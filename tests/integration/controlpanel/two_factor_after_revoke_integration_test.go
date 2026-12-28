//go:build integration

// e2e:bucket a

package controlpanel_test

// Two-factor writes and two-factor attempts of a person who has the old
// password, against a disable and a reset.

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/twofactor"
)

const (
	twoFactorDisablePath    = pathControlPanel + "/account/2fa/disable"
	twoFactorRegeneratePath = pathControlPanel + "/account/2fa/backup-codes"
)

func backupCodeHashes(t *testing.T, raw *pgxpool.Pool, userID int64) string {
	t.Helper()
	var all string
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(encode(code_hash, 'hex'), ',' ORDER BY code_hash), '')
		 FROM control_panel_user_totp_backup_codes WHERE control_panel_user_id = $1`, userID).Scan(&all))
	return all
}

// ownerSignsIn sends the password and returns the next page.
func ownerSignsIn(t *testing.T, base, email, password string) string {
	t.Helper()
	resp, _ := tfPostForm(t, newBrowser(t), base+tfLoginPath, url.Values{"email": {email}, "password": {password}})
	return resp.Header.Get("Location")
}

func disableThenEnable(t *testing.T, raw *pgxpool.Pool, base string, userID int64) {
	t.Helper()
	revocations[2].run(t, raw, base, nil, userID)
}

func TestControlPanelTwoFactorSetup_should_stay_off_when_a_disable_runs_before_the_confirm_write(t *testing.T) {
	// Arrange
	const email = "confirm-after-disable@example.com"
	gate := newGuardGate("name: GetControlPanelTOTP")
	srv, raw, cipher := startGatedControlPanel(t, gate)
	userID := createVerifiedUser(t, raw, email)
	other := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, other, srv.URL)
	tfPostForm(t, other, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	secret, _, found := storedTwoFactor(t, raw, cipher, userID)
	require.True(t, found)

	// Act
	done := make(chan error, 1)
	go func() {
		done <- postFormHeld(other, srv.URL+twoFactorConfirmPath,
			url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	}()
	<-gate.reached
	disableThenEnable(t, raw, srv.URL, userID)
	gate.open()
	require.NoError(t, <-done)

	// Assert
	assert.Equal(t, pathControlPanel, ownerSignsIn(t, srv.URL, email, tfTestPassword),
		"the user needs a code of a secret that was confirmed after the disable")
}

// Control: a confirm that starts after the disable is refused.
func TestControlPanelTwoFactorSetup_control_should_stay_off_when_the_confirm_starts_after_the_disable(t *testing.T) {
	const email = "confirm-after-disable@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	other := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, other, srv.URL)
	tfPostForm(t, other, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	secret, _, _ := storedTwoFactor(t, raw, cipher, userID)

	disableThenEnable(t, raw, srv.URL, userID)
	tfPostForm(t, other, srv.URL+twoFactorConfirmPath,
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})

	assert.Equal(t, pathControlPanel, ownerSignsIn(t, srv.URL, email, tfTestPassword))
}

// lateTwoFactorWrite is a write of a person with the old password and the
// authenticator. unchanged reports that the write did not land.
type lateTwoFactorWrite struct {
	name, path, gate string
	unchanged        func(t *testing.T, raw *pgxpool.Pool, cipher *twofactor.Cipher, userID int64, codesBefore string) bool
}

var lateTwoFactorWrites = []lateTwoFactorWrite{
	{"disable", twoFactorDisablePath, "name: SetControlPanelTOTPLastUsedStep",
		func(t *testing.T, raw *pgxpool.Pool, cipher *twofactor.Cipher, userID int64, _ string) bool {
			_, on, _ := storedTwoFactor(t, raw, cipher, userID)
			return on
		}},
	{"backup_codes", twoFactorRegeneratePath, "name: SetControlPanelTOTPLastUsedStep",
		func(t *testing.T, raw *pgxpool.Pool, _ *twofactor.Cipher, userID int64, before string) bool {
			return backupCodeHashes(t, raw, userID) == before
		}},
}

func TestControlPanelTwoFactor_should_not_change_when_a_reset_runs_before_the_write(t *testing.T) {
	for _, w := range lateTwoFactorWrites {
		t.Run(w.name, func(t *testing.T) {
			// Arrange
			const email = "late-write@example.com"
			gate := newGuardGate(w.gate)
			srv, raw, cipher := startGatedControlPanel(t, gate)
			userID := createVerifiedUser(t, raw, email)
			other := signedInBrowser(t, srv.URL, email)
			secret := enrollTwoFactor(t, raw, cipher, userID, email)
			before := backupCodeHashes(t, raw, userID)
			csrf := pageCSRF(t, other, srv.URL)

			// Act
			done := make(chan error, 1)
			go func() {
				done <- postFormHeld(other, srv.URL+w.path,
					url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
			}()
			<-gate.reached
			resetPassword(t, raw, srv.URL, userID)
			gate.open()
			require.NoError(t, <-done)

			// Assert
			assert.True(t, w.unchanged(t, raw, cipher, userID, before), "a write with the old password landed after the reset")
		})
	}
}

// Control: the same write that starts after the reset is refused.
func TestControlPanelTwoFactor_control_should_not_change_when_the_write_starts_after_the_reset(t *testing.T) {
	for _, w := range lateTwoFactorWrites {
		t.Run(w.name, func(t *testing.T) {
			const email = "late-write@example.com"
			srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
			userID := createVerifiedUser(t, raw, email)
			other := signedInBrowser(t, srv.URL, email)
			secret := enrollTwoFactor(t, raw, cipher, userID, email)
			before := backupCodeHashes(t, raw, userID)
			csrf := pageCSRF(t, other, srv.URL)

			resetPassword(t, raw, srv.URL, userID)
			tfPostForm(t, other, srv.URL+w.path,
				url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})

			assert.True(t, w.unchanged(t, raw, cipher, userID, before))
		})
	}
}

// ownerPassesTwoFactor signs in with the new password and a correct code.
func ownerPassesTwoFactor(t *testing.T, raw *pgxpool.Pool, base, email, secret string, userID int64) int {
	t.Helper()
	owner := newBrowser(t)
	resp, _ := tfPostForm(t, owner, base+tfLoginPath, url.Values{"email": {email}, "password": {newTestPassword}})
	require.Equal(t, tfChallenge, resp.Header.Get("Location"))
	resetTOTPStep(t, raw, userID)
	status, err := postCode(owner, base, totpNow(t, secret), false)
	require.NoError(t, err)
	return status
}

// No race: the pending cookie of the old password, after the reset.
func TestControlPanelTwoFactor_should_let_the_owner_in_when_an_old_pending_cookie_sends_wrong_codes_after_the_reset(t *testing.T) {
	// Arrange
	const email = "old-cookie@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, userID, email)
	other := challengeBrowser(t, srv.URL, email)

	// Act
	resetPassword(t, raw, srv.URL, userID)
	for range twofactor.MaxAttempts {
		_, err := postCode(other, srv.URL, wrongTOTPCode(t, secret), false)
		require.NoError(t, err)
	}

	// Assert
	assert.Equal(t, http.StatusSeeOther, ownerPassesTwoFactor(t, raw, srv.URL, email, secret, userID),
		"the old password still locks the owner out after the reset")
}

// Control: a person with only the old password and no old cookie.
func TestControlPanelTwoFactor_control_should_let_the_owner_in_when_the_old_password_has_no_pending_cookie(t *testing.T) {
	const email = "old-cookie@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, userID, email)

	resetPassword(t, raw, srv.URL, userID)
	other := newBrowser(t)
	resp, _ := tfPostForm(t, other, srv.URL+tfLoginPath, loginForm(email))
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	for range twofactor.MaxAttempts {
		_, err := postCode(other, srv.URL, wrongTOTPCode(t, secret), false)
		require.NoError(t, err)
	}

	assert.Equal(t, http.StatusSeeOther, ownerPassesTwoFactor(t, raw, srv.URL, email, secret, userID))
}

// A database error is not an ended sign-in: the person keeps the first step.
func TestControlPanelTwoFactor_should_answer_500_when_the_database_fails_before_the_code(t *testing.T) {
	const email = "outage@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, userID, email)
	c := challengeBrowser(t, srv.URL, email)
	_, err := raw.Exec(context.Background(), `ALTER TABLE control_panel_users RENAME TO control_panel_users_away`)
	require.NoError(t, err)

	resp, _ := tfPostForm(t, c, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, secret)}})

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Empty(t, resp.Header.Values("Set-Cookie"), "the cookie of the first step must stay")
}
