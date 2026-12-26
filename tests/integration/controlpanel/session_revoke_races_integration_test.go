//go:build integration

// e2e:bucket a

package controlpanel_test

// Old credentials of a control panel user against a password reset, a
// password change, a disable, and the start of two-factor sign-in.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/verifycode"
)

const newTestPassword = "a-new-password-of-the-owner"

// opensAccountPage reports whether the browser has a session that works.
func opensAccountPage(t *testing.T, c *http.Client, base string) bool {
	t.Helper()
	resp, _ := browserGet(t, c, base+accountPagePath)
	return resp.StatusCode == http.StatusOK
}

// resetPassword sets newTestPassword through a reset link of the user.
func resetPassword(t *testing.T, raw *pgxpool.Pool, base string, userID int64) {
	t.Helper()
	const token = "reset-token-of-the-owner"
	hash := sha256.Sum256([]byte(token))
	_, err := raw.Exec(context.Background(),
		`INSERT INTO control_panel_password_resets (control_panel_user_id, token_hash, expires_at)
		 VALUES ($1, $2, now() + interval '1 hour')`, userID, hash[:])
	require.NoError(t, err)
	resp, body := tfPostForm(t, newBrowser(t), base+pathControlPanel+"/reset-password",
		url.Values{"token": {token}, "password": {newTestPassword}})
	require.Less(t, resp.StatusCode, http.StatusBadRequest, body)
	var stored []byte
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT password_hash FROM control_panel_users WHERE id = $1`, userID).Scan(&stored))
	require.NoError(t, bcrypt.CompareHashAndPassword(stored, []byte(newTestPassword)), "the reset must set the password")
}

// createPlatformAdmin makes a platform admin and signs in.
func createPlatformAdmin(t *testing.T, raw *pgxpool.Pool, base string) (*http.Client, string) {
	t.Helper()
	id := createVerifiedUser(t, raw, "platform@example.com")
	_, err := raw.Exec(context.Background(), `UPDATE control_panel_users SET is_platform_admin = true WHERE id = $1`, id)
	require.NoError(t, err)
	c := signedInBrowser(t, base, "platform@example.com")
	return c, latestCSRF(t, raw, id)
}

// revocation ends the access of a user. The user is signed in as owner.
type revocation struct {
	name string
	run  func(t *testing.T, raw *pgxpool.Pool, base string, owner *http.Client, userID int64)
}

var revocations = []revocation{
	{"password_reset", func(t *testing.T, raw *pgxpool.Pool, base string, _ *http.Client, userID int64) {
		resetPassword(t, raw, base, userID)
	}},
	{"password_change", func(t *testing.T, _ *pgxpool.Pool, base string, owner *http.Client, _ int64) {
		resp, body := tfPostForm(t, owner, base+accountPagePath, url.Values{
			"_csrf": {pageCSRF(t, owner, base)}, "current_password": {tfTestPassword}, "new_password": {newTestPassword},
		})
		require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	}},
	{"disable_then_enable", func(t *testing.T, raw *pgxpool.Pool, base string, _ *http.Client, userID int64) {
		admin, csrf := createPlatformAdmin(t, raw, base)
		for _, action := range []string{"disable", "enable"} {
			resp, body := tfPostForm(t, admin, fmt.Sprintf("%s%s/admin/users/%d/%s", base, pathControlPanel, userID, action),
				url.Values{"_csrf": {csrf}})
			require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
		}
	}},
}

// The sign-in compared the old password and has not made its session.
func TestControlPanelSignIn_should_have_no_session_when_the_access_ends_after_the_password_compare(t *testing.T) {
	for _, rev := range revocations {
		t.Run(rev.name, func(t *testing.T) {
			// Arrange
			const email = "race@example.com"
			gate := newQueryGate("name: RecordControlPanelLoginSuccess")
			srv, raw, _ := startGatedControlPanel(t, gate)
			userID := createVerifiedUser(t, raw, email)
			owner := signedInBrowser(t, srv.URL, email)
			attacker := newBrowser(t)

			// Act
			done := make(chan error, 1)
			go func() { done <- postFormHeld(attacker, srv.URL+tfLoginPath, loginForm(email)) }()
			<-gate.reached
			rev.run(t, raw, srv.URL, owner, userID)
			gate.open()
			require.NoError(t, <-done)

			// Assert
			assert.False(t, opensAccountPage(t, attacker, srv.URL),
				"a sign-in with the old password has a session after the access ended")
		})
	}
}

// Control: a session from before the revocation is dead.
func TestControlPanelSignIn_control_should_end_a_session_that_is_older_than_the_revocation(t *testing.T) {
	for _, rev := range revocations {
		t.Run(rev.name, func(t *testing.T) {
			const email = "race@example.com"
			srv, raw, _ := startGatedControlPanel(t, newQueryGate("no query"))
			userID := createVerifiedUser(t, raw, email)
			owner := signedInBrowser(t, srv.URL, email)
			attacker := signedInBrowser(t, srv.URL, email)
			require.True(t, opensAccountPage(t, attacker, srv.URL))

			rev.run(t, raw, srv.URL, owner, userID)

			assert.False(t, opensAccountPage(t, attacker, srv.URL))
		})
	}
}

// No race: the two-factor step of a sign-in with the old password.
func TestControlPanelTwoFactor_should_refuse_the_pending_cookie_of_the_old_password(t *testing.T) {
	for _, rev := range revocations[:2] {
		t.Run(rev.name, func(t *testing.T) {
			// Arrange
			const email = "pending@example.com"
			srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
			userID := createVerifiedUser(t, raw, email)
			owner := signedInBrowser(t, srv.URL, email)
			secret := enrollTwoFactor(t, raw, cipher, userID, email)
			attacker := challengeBrowser(t, srv.URL, email)

			// Act
			rev.run(t, raw, srv.URL, owner, userID)
			tfPostForm(t, attacker, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, secret)}, "trust_device": {"1"}})

			// Assert
			assert.False(t, opensAccountPage(t, attacker, srv.URL),
				"the first step with the old password gives a session after the password changed")
		})
	}
}

// Control: the old password itself is refused after the reset.
func TestControlPanelTwoFactor_control_should_refuse_a_new_first_step_with_the_old_password(t *testing.T) {
	const email = "pending@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	enrollTwoFactor(t, raw, cipher, userID, email)

	resetPassword(t, raw, srv.URL, userID)
	resp, _ := tfPostForm(t, newBrowser(t), srv.URL+tfLoginPath, loginForm(email))

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

// The device row is written after the reset deleted all devices.
func TestControlPanelTwoFactor_should_have_no_trusted_device_when_a_reset_runs_before_the_device_insert(t *testing.T) {
	// Arrange
	const email = "device@example.com"
	gate := newQueryGate("name: CreateControlPanelTrustedDevice")
	srv, raw, cipher := startGatedControlPanel(t, gate)
	userID := createVerifiedUser(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, userID, email)
	attacker := challengeBrowser(t, srv.URL, email)

	// Act
	done := make(chan error, 1)
	go func() {
		done <- postFormHeld(attacker, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, secret)}, "trust_device": {"1"}})
	}()
	<-gate.reached
	resetPassword(t, raw, srv.URL, userID)
	gate.open()
	require.NoError(t, <-done)

	// Assert
	var devices int
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_trusted_devices WHERE control_panel_user_id = $1`, userID).Scan(&devices))
	assert.Equal(t, 0, devices, "trusted devices after the reset")
}

// Control: a device from before the reset is deleted.
func TestControlPanelTwoFactor_control_should_delete_a_trusted_device_that_is_older_than_the_reset(t *testing.T) {
	const email = "device@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, userID, email)
	attacker := challengeBrowser(t, srv.URL, email)
	tfPostForm(t, attacker, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, secret)}, "trust_device": {"1"}})
	require.NotNil(t, jarCookie(t, attacker, srv.URL, trustedDeviceCookieName))

	resetPassword(t, raw, srv.URL, userID)

	var devices int
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_trusted_devices WHERE control_panel_user_id = $1`, userID).Scan(&devices))
	assert.Equal(t, 0, devices)
}

// confirmTwoFactor turns two-factor sign-in on through the account pages.
func confirmTwoFactor(t *testing.T, raw *pgxpool.Pool, cipher *twofactor.Cipher, base string, owner *http.Client, userID int64) {
	t.Helper()
	csrf := pageCSRF(t, owner, base)
	tfPostForm(t, owner, base+twoFactorSetupPath, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	secret, _, found := storedTwoFactor(t, raw, cipher, userID)
	require.True(t, found)
	resp, body := tfPostForm(t, owner, base+twoFactorConfirmPath,
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	_, on, _ := storedTwoFactor(t, raw, cipher, userID)
	require.True(t, on)
}

// The sign-in read "two-factor is off" and has not made its session.
func TestControlPanelSignIn_should_have_no_session_when_two_factor_starts_after_the_two_factor_read(t *testing.T) {
	// Arrange
	const email = "enable@example.com"
	gate := newQueryGate("name: CreateControlPanelSession")
	srv, raw, cipher := startGatedControlPanel(t, gate)
	userID := createVerifiedUser(t, raw, email)
	owner := signedInBrowser(t, srv.URL, email)
	attacker := newBrowser(t)

	// Act
	done := make(chan error, 1)
	go func() { done <- postFormHeld(attacker, srv.URL+tfLoginPath, loginForm(email)) }()
	<-gate.reached
	confirmTwoFactor(t, raw, cipher, srv.URL, owner, userID)
	gate.open()
	require.NoError(t, <-done)

	// Assert
	assert.False(t, opensAccountPage(t, attacker, srv.URL),
		"a session with no second factor works after two-factor sign-in was turned on")
}

// Control: the confirm ends the other sessions that exist.
func TestControlPanelSignIn_control_should_end_other_sessions_when_two_factor_starts(t *testing.T) {
	const email = "enable@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	owner := signedInBrowser(t, srv.URL, email)
	attacker := signedInBrowser(t, srv.URL, email)

	confirmTwoFactor(t, raw, cipher, srv.URL, owner, userID)

	assert.False(t, opensAccountPage(t, attacker, srv.URL))
}

// A confirm that compared the old password commits after the reset.
func TestControlPanelTwoFactorSetup_should_stay_off_when_the_password_is_reset_before_the_confirm_write(t *testing.T) {
	// Arrange: the attacker has the old password and a session.
	const email = "confirm-after-reset@example.com"
	gate := newQueryGate("name: ConfirmControlPanelTOTP")
	srv, raw, cipher := startGatedControlPanel(t, gate)
	userID := createVerifiedUser(t, raw, email)
	attacker := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, attacker, srv.URL)
	tfPostForm(t, attacker, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	secret, _, found := storedTwoFactor(t, raw, cipher, userID)
	require.True(t, found)

	// Act
	done := make(chan error, 1)
	go func() {
		done <- postFormHeld(attacker, srv.URL+twoFactorConfirmPath,
			url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	}()
	<-gate.reached
	resetPassword(t, raw, srv.URL, userID)
	gate.open()
	require.NoError(t, <-done)
	resp, _ := tfPostForm(t, newBrowser(t), srv.URL+tfLoginPath, url.Values{"email": {email}, "password": {newTestPassword}})

	// Assert
	assert.Equal(t, pathControlPanel, resp.Header.Get("Location"),
		"the owner needs a code of a secret of the attacker after the reset")
}

// Control: a confirm that starts after the reset is refused.
func TestControlPanelTwoFactorSetup_control_should_stay_off_when_the_confirm_starts_after_the_reset(t *testing.T) {
	const email = "confirm-after-reset@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	attacker := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, attacker, srv.URL)
	tfPostForm(t, attacker, srv.URL+twoFactorSetupPath, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	secret, _, _ := storedTwoFactor(t, raw, cipher, userID)

	resetPassword(t, raw, srv.URL, userID)
	tfPostForm(t, attacker, srv.URL+twoFactorConfirmPath,
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	resp, _ := tfPostForm(t, newBrowser(t), srv.URL+tfLoginPath, url.Values{"email": {email}, "password": {newTestPassword}})

	assert.Equal(t, pathControlPanel, resp.Header.Get("Location"))
}

// lockSignIn sends wrong passwords until the account is locked, then moves
// the end of the lock to the past.
func lockSignIn(t *testing.T, raw *pgxpool.Pool, base, email string) {
	t.Helper()
	for range 10 {
		tfPostForm(t, newBrowser(t), base+tfLoginPath, url.Values{"email": {email}, "password": {"wrong-password-1"}})
	}
	tag, err := raw.Exec(context.Background(),
		`UPDATE control_panel_users SET locked_until = now() - interval '1 second' WHERE email = $1 AND locked_until > now()`, email)
	require.NoError(t, err)
	require.Equal(t, int64(1), tag.RowsAffected(), "ten wrong passwords must lock the account")
}

// After the first lock, one wrong password locks the account again.
func TestControlPanelSignIn_should_not_lock_again_after_one_wrong_password_when_a_lock_has_ended(t *testing.T) {
	// Arrange
	const email = "relock@example.com"
	srv, raw, _ := startGatedControlPanel(t, newQueryGate("no query"))
	createVerifiedUser(t, raw, email)
	lockSignIn(t, raw, srv.URL, email)

	// Act
	tfPostForm(t, newBrowser(t), srv.URL+tfLoginPath, url.Values{"email": {email}, "password": {"wrong-password-1"}})
	resp, _ := tfPostForm(t, newBrowser(t), srv.URL+tfLoginPath, loginForm(email))

	// Assert
	assert.Equal(t, pathControlPanel, resp.Header.Get("Location"), "the owner with the correct password is locked out")
}

// Control: the correct password works when the lock has ended.
func TestControlPanelSignIn_control_should_sign_in_with_the_correct_password_when_a_lock_has_ended(t *testing.T) {
	const email = "relock@example.com"
	srv, raw, _ := startGatedControlPanel(t, newQueryGate("no query"))
	createVerifiedUser(t, raw, email)
	lockSignIn(t, raw, srv.URL, email)

	resp, _ := tfPostForm(t, newBrowser(t), srv.URL+tfLoginPath, loginForm(email))

	assert.Equal(t, pathControlPanel, resp.Header.Get("Location"))
}

// An owner that was removed comes back through an invite that they made.
func TestInviteAccept_should_refuse_the_invite_of_a_removed_member(t *testing.T) {
	// Arrange
	p := newTokenPanel(t, false)
	stays := addTeamOwner(t, p, "stays@example.com")
	removed := addTeamOwner(t, p, "removed@example.com")
	const code = "invite-of-the-removed-owner"
	_, err := p.raw.Exec(context.Background(),
		`INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
		 VALUES ('second-address@example.com', $1, 'tenant_admin', $2, $3, $4)`,
		p.tenantID, verifycode.HashToken(code), time.Now().Add(time.Hour), removed.userID)
	require.NoError(t, err)

	// Act
	removeTeamMember(t, p.srv.URL, p.tenantID, stays, removed.membershipID)
	acceptURL := p.srv.URL + inviteAcceptPath
	browser := newBrowser(t)
	page, _ := browserGet(t, browser, acceptURL+"?code="+code)
	if page.StatusCode == http.StatusOK {
		form := acceptForm(t, browser, acceptURL, code)
		form.Set("password", tfTestPassword)
		tfPostForm(t, browser, acceptURL, form)
	}
	resp, _ := browserGet(t, browser, fmt.Sprintf("%s%s/tenants/%d/projects", p.srv.URL, pathControlPanel, p.tenantID))

	// Assert
	assert.NotEqual(t, http.StatusOK, resp.StatusCode, "the removed owner opens the tenant with a second address")
}

// Control: a disable of the inviter ends the same invite.
func TestInviteAccept_control_should_refuse_the_invite_of_a_disabled_member(t *testing.T) {
	p := newTokenPanel(t, false)
	disabled := addTeamOwner(t, p, "disabled@example.com")
	const code = "invite-of-the-disabled-owner"
	_, err := p.raw.Exec(context.Background(),
		`INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
		 VALUES ('second-address@example.com', $1, 'tenant_admin', $2, $3, $4)`,
		p.tenantID, verifycode.HashToken(code), time.Now().Add(time.Hour), disabled.userID)
	require.NoError(t, err)
	admin, csrf := createPlatformAdmin(t, p.raw, p.srv.URL)

	tfPostForm(t, admin, fmt.Sprintf("%s%s/admin/users/%d/disable", p.srv.URL, pathControlPanel, disabled.userID), url.Values{"_csrf": {csrf}})
	resp, _ := browserGet(t, newBrowser(t), p.srv.URL+inviteAcceptPath+"?code="+code)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestInviteRevoke_should_revoke_a_platform_admin_invite(t *testing.T) {
	// Arrange
	p := newTokenPanel(t, false)
	admin, csrf := createPlatformAdmin(t, p.raw, p.srv.URL)
	var adminID, inviteID int64
	require.NoError(t, p.raw.QueryRow(context.Background(), `SELECT id FROM control_panel_users WHERE email = 'platform@example.com'`).Scan(&adminID))
	require.NoError(t, p.authz.ReloadPolicy())
	_, err := p.raw.Exec(context.Background(),
		`INSERT INTO casbin_rule (ptype, v0, v1, v2) VALUES ('g', $1, 'role:platform_admin', '*') ON CONFLICT DO NOTHING`, fmt.Sprintf("control_panel:user:%d", adminID))
	require.NoError(t, err)
	require.NoError(t, p.authz.ReloadPolicy())
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`INSERT INTO control_panel_invitations (email, role, code_hash, expires_at, invited_by_user_id)
		 VALUES ('wrong-address@example.com', 'platform_admin', $1, $2, $3) RETURNING id`,
		verifycode.HashToken("platform-invite"), time.Now().Add(time.Hour), adminID).Scan(&inviteID))

	// Act
	tfPostForm(t, admin, fmt.Sprintf("%s%s/admin/team/invites/%d/revoke", p.srv.URL, pathControlPanel, inviteID), url.Values{"_csrf": {csrf}})

	// Assert
	var revoked bool
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT revoked_at IS NOT NULL FROM control_panel_invitations WHERE id = $1`, inviteID).Scan(&revoked))
	assert.True(t, revoked, "a platform admin cannot take back a platform-admin invite")
}

// Control: the tenant route revokes an invite of the tenant.
func TestInviteRevoke_control_should_revoke_a_tenant_invite(t *testing.T) {
	p := newTokenPanel(t, false)
	owner := addTeamOwner(t, p, "owner@example.com")
	var inviteID int64
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
		 VALUES ('wrong-address@example.com', $1, 'tenant_admin', $2, $3, $4) RETURNING id`,
		p.tenantID, verifycode.HashToken("tenant-invite"), time.Now().Add(time.Hour), owner.userID).Scan(&inviteID))

	tfPostForm(t, owner.client, fmt.Sprintf("%s%s/tenants/%d/team/invites/%d/revoke", p.srv.URL, pathControlPanel, p.tenantID, inviteID), url.Values{"_csrf": {owner.csrf}})

	var revoked bool
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT revoked_at IS NOT NULL FROM control_panel_invitations WHERE id = $1`, inviteID).Scan(&revoked))
	assert.True(t, revoked)
}

// The platform route is only for platform-admin invites.
func TestInviteRevoke_should_not_revoke_a_tenant_invite_on_the_platform_route(t *testing.T) {
	p := newTokenPanel(t, false)
	owner := addTeamOwner(t, p, "owner@example.com")
	admin, csrf := createPlatformAdmin(t, p.raw, p.srv.URL)
	var inviteID int64
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
		 VALUES ('second@example.com', $1, 'tenant_admin', $2, $3, $4) RETURNING id`,
		p.tenantID, verifycode.HashToken("tenant-invite"), time.Now().Add(time.Hour), owner.userID).Scan(&inviteID))

	resp, _ := tfPostForm(t, admin, fmt.Sprintf("%s%s/admin/team/invites/%d/revoke", p.srv.URL, pathControlPanel, inviteID), url.Values{"_csrf": {csrf}})

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestInviteRevoke_should_refuse_the_platform_route_for_a_tenant_owner(t *testing.T) {
	p := newTokenPanel(t, false)
	owner := addTeamOwner(t, p, "owner@example.com")

	resp, _ := tfPostForm(t, owner.client, p.srv.URL+pathControlPanel+"/admin/team/invites/1/revoke", url.Values{"_csrf": {owner.csrf}})

	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}
