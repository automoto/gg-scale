//go:build integration

// e2e:bucket a

package controlpanel_test

// A write whose permission check passed before the right of the person ended.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/verifycode"
)

// slowForm sends the headers of a form post and waits until the handler reads
// the body: the server answers "100 Continue" at that moment. The returned
// function sends the body and returns the status.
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
		code := <-status
		require.NotEqual(t, http.StatusUnprocessableEntity, code, "the input of the test is not valid")
		return code
	}
}

func openInvites(t *testing.T, raw *pgxpool.Pool, inviter int64) int {
	t.Helper()
	var n int
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_invitations
		 WHERE invited_by_user_id = $1 AND revoked_at IS NULL AND accepted_at IS NULL`, inviter).Scan(&n))
	return n
}

func teamInviteURL(base string, tenantID int64) string {
	return fmt.Sprintf("%s%s/tenants/%d/team/invite", base, pathControlPanel, tenantID)
}

func inviteForm(csrf string) url.Values {
	return url.Values{"_csrf": {csrf}, "email": {"second-address@example.com"}, "role": {"tenant_admin"}}
}

func TestTeamInvite_should_not_exist_when_the_member_is_removed_while_the_body_arrives(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")

	finish := slowForm(t, b.client, teamInviteURL(p.srv.URL, p.tenantID), b.csrf, inviteForm(b.csrf))
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)
	finish()

	assert.Equal(t, 0, openInvites(t, p.raw, b.userID), "open invites of a removed member")
}

// The full way back: the removed member accepts the invite with a second
// address and is an admin of the tenant again.
func TestTeamInvite_should_not_bring_a_removed_member_back_through_a_second_address(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	finish := slowForm(t, b.client, teamInviteURL(p.srv.URL, p.tenantID), b.csrf, inviteForm(b.csrf))
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)
	finish()

	// The mail holds the code. Here the row gets a code that the test knows.
	const code = "code-from-the-invite-mail"
	_, err := p.raw.Exec(context.Background(),
		`UPDATE control_panel_invitations SET code_hash = $1 WHERE invited_by_user_id = $2`, verifycode.HashToken(code), b.userID)
	require.NoError(t, err)
	second := newBrowser(t)
	acceptURL := p.srv.URL + inviteAcceptPath
	resp, _ := browserGet(t, second, acceptURL+"?code="+code)
	if resp.StatusCode == http.StatusOK {
		form := acceptForm(t, second, acceptURL, code)
		form.Set("password", tfTestPassword)
		tfPostForm(t, second, acceptURL, form)
	}

	var members int
	require.NoError(t, p.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_memberships m JOIN control_panel_users u ON u.id = m.control_panel_user_id
		 WHERE m.tenant_id = $1 AND u.email = 'second-address@example.com'`, p.tenantID).Scan(&members))
	assert.Equal(t, 0, members, "the removed member is in the team again")
}

// Control: an invite that exists when the member is removed is revoked.
func TestTeamInvite_control_should_be_revoked_when_the_member_is_removed_later(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")

	status := slowForm(t, b.client, teamInviteURL(p.srv.URL, p.tenantID), b.csrf, inviteForm(b.csrf))()
	require.Equal(t, http.StatusSeeOther, status)
	require.Equal(t, 1, openInvites(t, p.raw, b.userID))
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)

	assert.Equal(t, 0, openInvites(t, p.raw, b.userID))
}

// No slow body: the second server has the policy from before the remove.
func TestTeamInvite_should_not_exist_when_a_removed_member_uses_another_server(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	other := secondPanelServer(t, p)
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)

	resp, _ := tfPostForm(t, b.client, teamInviteURL(other.URL, p.tenantID), inviteForm(b.csrf))
	require.NotEqual(t, http.StatusUnprocessableEntity, resp.StatusCode, "the input of the test is not valid")

	assert.Equal(t, 0, openInvites(t, p.raw, b.userID))
}

// Control: the server that removed the member refuses the same post.
func TestTeamInvite_control_should_not_exist_when_a_removed_member_uses_the_same_server(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)

	resp, _ := tfPostForm(t, b.client, teamInviteURL(p.srv.URL, p.tenantID), inviteForm(b.csrf))

	assert.Equal(t, []int{http.StatusForbidden, 0}, []int{resp.StatusCode, openInvites(t, p.raw, b.userID)})
}

// platformAdmin is a platform admin that is signed in.
type platformAdmin struct {
	client *http.Client
	csrf   string
	id     int64
}

func addPlatformAdmin(t *testing.T, p tokenPanel, email string) platformAdmin {
	t.Helper()
	id := createPlatformAdminUser(t, p.raw, email)
	require.NoError(t, p.authz.ReloadPolicy())
	c := signedInBrowser(t, p.srv.URL, email)
	return platformAdmin{client: c, csrf: latestCSRF(t, p.raw, id), id: id}
}

func userToggleURL(base string, id int64, action string) string {
	return fmt.Sprintf("%s%s/admin/users/%d/%s", base, pathControlPanel, id, action)
}

func disableUser(t *testing.T, p tokenPanel, actor platformAdmin, id int64) {
	t.Helper()
	resp, body := tfPostForm(t, actor.client, userToggleURL(p.srv.URL, id, "disable"), url.Values{"_csrf": {actor.csrf}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	require.True(t, userDisabled(t, p.raw, id), "the disable must work first")
}

func userDisabled(t *testing.T, raw *pgxpool.Pool, id int64) bool {
	t.Helper()
	var disabled bool
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT disabled_at IS NOT NULL FROM control_panel_users WHERE id = $1`, id).Scan(&disabled))
	return disabled
}

func TestPlatformAdmin_should_stay_disabled_when_an_enable_of_the_person_is_open(t *testing.T) {
	p := newTokenPanel(t, false)
	good := addPlatformAdmin(t, p, "good@example.com")
	bad := addPlatformAdmin(t, p, "bad@example.com")

	finish := slowForm(t, bad.client, userToggleURL(p.srv.URL, bad.id, "enable"), bad.csrf, url.Values{})
	disableUser(t, p, good, bad.id)
	status := finish()

	assert.Equal(t, http.StatusForbidden, status)
	assert.True(t, userDisabled(t, p.raw, bad.id), "a disabled platform admin enabled their own user")
}

// Control: the same post after the disable is refused.
func TestPlatformAdmin_control_should_stay_disabled_when_the_enable_starts_after_the_disable(t *testing.T) {
	p := newTokenPanel(t, false)
	good := addPlatformAdmin(t, p, "good@example.com")
	bad := addPlatformAdmin(t, p, "bad@example.com")
	disableUser(t, p, good, bad.id)

	tfPostForm(t, bad.client, userToggleURL(p.srv.URL, bad.id, "enable"), url.Values{"_csrf": {bad.csrf}})

	assert.True(t, userDisabled(t, p.raw, bad.id))
}

func TestPlatformAdmin_should_have_no_open_invite_when_the_disable_runs_while_the_body_arrives(t *testing.T) {
	p := newTokenPanel(t, false)
	good := addPlatformAdmin(t, p, "good@example.com")
	bad := addPlatformAdmin(t, p, "bad@example.com")

	finish := slowForm(t, bad.client, p.srv.URL+pathControlPanel+"/admin/team/invite", bad.csrf,
		url.Values{"email": {"second-address@example.com"}})
	disableUser(t, p, good, bad.id)
	finish()

	assert.Equal(t, 0, openInvites(t, p.raw, bad.id), "open platform admin invites of a disabled platform admin")
}

// Control: an invite that exists when the person is disabled is revoked.
func TestPlatformAdmin_control_should_have_no_open_invite_when_the_disable_runs_later(t *testing.T) {
	p := newTokenPanel(t, false)
	good := addPlatformAdmin(t, p, "good@example.com")
	bad := addPlatformAdmin(t, p, "bad@example.com")
	status := slowForm(t, bad.client, p.srv.URL+pathControlPanel+"/admin/team/invite", bad.csrf,
		url.Values{"email": {"second-address@example.com"}})()
	require.Equal(t, http.StatusSeeOther, status)
	require.Equal(t, 1, openInvites(t, p.raw, bad.id))

	disableUser(t, p, good, bad.id)

	assert.Equal(t, 0, openInvites(t, p.raw, bad.id))
}

func newPublicKeyPEM(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(pub)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func customTokenURL(base string, tenantID int64) string {
	return fmt.Sprintf("%s%s/tenants/%d/settings/custom-token", base, pathControlPanel, tenantID)
}

func hasCustomTokenKey(t *testing.T, raw *pgxpool.Pool, tenantID int64) bool {
	t.Helper()
	var set bool
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT coalesce(custom_token_public_key, '') <> '' FROM tenants WHERE id = $1`, tenantID).Scan(&set))
	return set
}

func TestCustomTokenKey_should_not_change_when_the_member_is_removed_while_the_body_arrives(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")

	finish := slowForm(t, b.client, customTokenURL(p.srv.URL, p.tenantID), b.csrf,
		url.Values{"custom_token_public_key": {newPublicKeyPEM(t)}})
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)
	finish()

	assert.False(t, hasCustomTokenKey(t, p.raw, p.tenantID), "the key of a removed member signs players in")
}

// Control: the same post after the remove is refused.
func TestCustomTokenKey_control_should_not_change_when_the_member_was_removed_before(t *testing.T) {
	p := newTokenPanel(t, false)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	removeTeamMember(t, p.srv.URL, p.tenantID, a, b.membershipID)

	tfPostForm(t, b.client, customTokenURL(p.srv.URL, p.tenantID),
		url.Values{"_csrf": {b.csrf}, "custom_token_public_key": {newPublicKeyPEM(t)}})

	assert.False(t, hasCustomTokenKey(t, p.raw, p.tenantID))
}

func TestCustomTokenKey_should_not_change_when_the_role_goes_down_while_the_body_arrives(t *testing.T) {
	p := newTokenPanel(t, false)
	addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")

	finish := slowForm(t, b.client, customTokenURL(p.srv.URL, p.tenantID), b.csrf,
		url.Values{"custom_token_public_key": {newPublicKeyPEM(t)}})
	_, err := p.raw.Exec(context.Background(),
		`UPDATE control_panel_memberships SET role = 'member' WHERE id = $1`, b.membershipID)
	require.NoError(t, err)

	assert.Equal(t, http.StatusForbidden, finish())
	assert.False(t, hasCustomTokenKey(t, p.raw, p.tenantID), "the key of a person who is only a member signs players in")
}
