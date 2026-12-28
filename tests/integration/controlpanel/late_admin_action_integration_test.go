//go:build integration

// e2e:bucket a

package controlpanel_test

// Admin actions, and a password change, that land after the person lost the
// right to do them.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func removeMemberURL(base string, tenantID, membershipID int64) string {
	return fmt.Sprintf("%s%s/tenants/%d/team/members/%d/remove", base, pathControlPanel, tenantID, membershipID)
}

func isMember(t *testing.T, raw *pgxpool.Pool, membershipID int64) bool {
	t.Helper()
	var n int
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_memberships WHERE id = $1`, membershipID).Scan(&n))
	return n == 1
}

func TestTeamRemove_should_not_remove_an_owner_when_the_actor_is_removed_while_the_body_arrives(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	addTeamOwner(t, p, "owner-c@example.com")

	finish := slowForm(t, b.client, removeMemberURL(p.srv.URL, p.tenantID, a.membershipID), b.csrf, url.Values{})
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)
	t.Logf("remove by a removed owner: %d", finish())

	assert.True(t, isMember(t, p.raw, a.membershipID), "a removed owner removed another owner")
}

// Control: the same post after the remove is refused.
func TestTeamRemove_control_should_not_remove_an_owner_when_the_actor_was_removed_before(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	addTeamOwner(t, p, "owner-c@example.com")
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)

	resp, _ := tfPostForm(t, b.client, removeMemberURL(p.srv.URL, p.tenantID, a.membershipID), url.Values{"_csrf": {b.csrf}})
	t.Logf("remove by a removed owner: %d", resp.StatusCode)

	assert.True(t, isMember(t, p.raw, a.membershipID))
}

// activeOwners counts the owners of the tenant that can sign in.
func activeOwners(t *testing.T, p tokenPanel) int {
	t.Helper()
	var n int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_memberships m JOIN control_panel_users u ON u.id = m.control_panel_user_id
		 WHERE m.tenant_id = $1 AND m.role = 'owner' AND u.disabled_at IS NULL`, p.tenantID).Scan(&n))
	return n
}

// The order of the model: the actor is disabled, not removed. The check of the
// last owner counts the disabled actor.
func TestTeamRemove_should_keep_an_owner_that_can_sign_in_when_the_actor_is_disabled_while_the_body_arrives(t *testing.T) {
	p := newTokenPanel(t, false)
	admin := addPlatformAdmin(t, p, "good@example.com")
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")

	finish := slowForm(t, b.client, removeMemberURL(p.srv.URL, p.tenantID, a.membershipID), b.csrf, url.Values{})
	disableUser(t, p, admin, b.userID)
	t.Logf("remove by a disabled owner: %d", finish())

	assert.Equal(t, 1, activeOwners(t, p), "owners of the tenant that can sign in")
}

// Control: the same post after the disable is refused.
func TestTeamRemove_control_should_keep_an_owner_that_can_sign_in_when_the_actor_was_disabled_before(t *testing.T) {
	p := newTokenPanel(t, false)
	admin := addPlatformAdmin(t, p, "good@example.com")
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	disableUser(t, p, admin, b.userID)

	tfPostForm(t, b.client, removeMemberURL(p.srv.URL, p.tenantID, a.membershipID), url.Values{"_csrf": {b.csrf}})

	assert.Equal(t, 1, activeOwners(t, p))
}

func TestPlatformAdmin_should_not_disable_an_admin_when_the_actor_is_disabled_while_the_body_arrives(t *testing.T) {
	p := newTokenPanel(t, false)
	good := addPlatformAdmin(t, p, "good@example.com")
	bad := addPlatformAdmin(t, p, "bad@example.com")
	addPlatformAdmin(t, p, "third@example.com")

	finish := slowForm(t, bad.client, userToggleURL(p.srv.URL, good.id, "disable"), bad.csrf, url.Values{})
	disableUser(t, p, good, bad.id)
	t.Logf("disable by a disabled admin: %d", finish())

	assert.False(t, userDisabled(t, p.raw, good.id), "a disabled platform admin disabled another admin")
}

// Control: the same post after the disable is refused.
func TestPlatformAdmin_control_should_not_disable_an_admin_when_the_actor_was_disabled_before(t *testing.T) {
	p := newTokenPanel(t, false)
	good := addPlatformAdmin(t, p, "good@example.com")
	bad := addPlatformAdmin(t, p, "bad@example.com")
	addPlatformAdmin(t, p, "third@example.com")
	disableUser(t, p, good, bad.id)

	tfPostForm(t, bad.client, userToggleURL(p.srv.URL, good.id, "disable"), url.Values{"_csrf": {bad.csrf}})

	assert.False(t, userDisabled(t, p.raw, good.id))
}

func passwordForm(csrf string) url.Values {
	return url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "new_password": {"a-password-of-the-other-person"}}
}

func TestControlPanelPassword_should_not_change_when_a_disable_runs_before_the_write(t *testing.T) {
	// Arrange
	const email = "password-after-disable@example.com"
	gate := newGuardGate("name: GetControlPanelUserByEmail")
	srv, raw, _ := startGatedControlPanel(t, gate)
	userID := createVerifiedUser(t, raw, email)
	other := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, other, srv.URL)

	// Act
	done := make(chan error, 1)
	go func() { done <- postFormHeld(other, srv.URL+accountPagePath, passwordForm(csrf)) }()
	<-gate.reached
	disableThenEnable(t, raw, srv.URL, userID)
	gate.open()
	require.NoError(t, <-done)

	// Assert
	assert.Equal(t, pathControlPanel, ownerSignsIn(t, srv.URL, email, tfTestPassword),
		"a session that a disable ended changed the password")
}

// Control: a change that starts after the disable is refused.
func TestControlPanelPassword_control_should_not_change_when_the_request_starts_after_the_disable(t *testing.T) {
	const email = "password-after-disable@example.com"
	srv, raw, _ := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	other := signedInBrowser(t, srv.URL, email)
	csrf := pageCSRF(t, other, srv.URL)

	disableThenEnable(t, raw, srv.URL, userID)
	resp, _ := tfPostForm(t, other, srv.URL+accountPagePath, passwordForm(csrf))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	assert.Equal(t, pathControlPanel, ownerSignsIn(t, srv.URL, email, tfTestPassword))
}

// Control: with one owner, the same remove is refused.
func TestTeamRemove_control_should_refuse_to_remove_the_only_owner(t *testing.T) {
	p := newTokenPanel(t, false)
	admin := addPlatformAdmin(t, p, "good@example.com")
	a := addTeamOwner(t, p, "owner-a@example.com")

	resp, _ := tfPostForm(t, admin.client, removeMemberURL(p.srv.URL, p.tenantID, a.membershipID), url.Values{"_csrf": {admin.csrf}})
	t.Logf("remove of the only owner: %d %s", resp.StatusCode, resp.Header.Get("Location"))

	assert.Equal(t, 1, activeOwners(t, p))
}
