//go:build integration

// e2e:bucket a

package controlpanel_test

// Two correct admin writes at the same time. The write guard locks a row
// before the handler takes its own locks.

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

	"github.com/automoto/gg-scale/internal/verifycode"
)

// postAsync sends a form and returns the status on the channel. With hold,
// the query gate of the panel stops the request.
func postAsync(t *testing.T, c *http.Client, rawURL string, form url.Values, hold bool) <-chan int {
	status := make(chan int, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, rawURL, strings.NewReader(form.Encode()))
		if err != nil {
			status <- 0
			return
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if hold {
			req.Header.Set(heldRequestHeader, "1")
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Log("post", rawURL, err)
			status <- 0
			return
		}
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	return status
}

// waitForLock returns when a statement of this database waits for a
// lock, or when the request ends without a wait.
func waitForLock(t *testing.T, raw *pgxpool.Pool, done <-chan int) (code int, ended bool) {
	t.Helper()
	for range 500 {
		var n int
		require.NoError(t, raw.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
		if n > 0 {
			return 0, false
		}
		select {
		case code = <-done:
			return code, true
		case <-time.After(10 * time.Millisecond):
		}
	}
	require.FailNow(t, "the request does not wait and does not end")
	return 0, false
}

// removeDuringWrite starts a write of owner B, stops it at gateQuery,
// and lets owner A remove B. It returns whether B is still a member.
func removeDuringWrite(t *testing.T, gateQuery, path string, form url.Values) (member bool, removeStatus, writeStatus int) {
	t.Helper()
	gate := newQueryGate(gateQuery)
	p := newPanel(t, panelPool{tracer: gate}, nil)
	t.Cleanup(gate.open)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	form.Set("_csrf", b.csrf)

	write := postAsync(t, b.client, p.tenantURL(path), form, true)
	waitFor(t, gate.reached, "the write of B holds the locks of the guard")
	remove := postAsync(t, a.client, removeMemberURL(p.srv.URL, p.tenantID, b.membershipID), url.Values{"_csrf": {a.csrf}}, false)
	removeStatus, ended := waitForLock(t, p.raw, remove)
	gate.open()
	writeStatus = <-write
	if !ended {
		removeStatus = <-remove
	}
	return isMember(t, p.raw, b.membershipID), removeStatus, writeStatus
}

func TestGuard_should_remove_the_member_when_the_member_creates_a_project_at_that_moment(t *testing.T) {
	member, removeStatus, writeStatus := removeDuringWrite(t, "name: GetTenantQuotaContextLocked", "/projects", url.Values{"name": {"second game"}})

	assert.False(t, member, "B is still an owner: remove %d, write %d", removeStatus, writeStatus)
}

func TestGuard_should_remove_the_member_when_the_member_sets_the_token_key_at_that_moment(t *testing.T) {
	member, removeStatus, writeStatus := removeDuringWrite(t, "UPDATE tenants", "/settings/custom-token", url.Values{"custom_token_public_key": {newPublicKeyPEM(t)}})

	assert.False(t, member, "B is still an owner: remove %d, write %d", removeStatus, writeStatus)
}

func TestAcceptInvite_should_not_deadlock_with_a_remove_of_the_same_member(t *testing.T) {
	gate := newQueryGate("name: CreateControlPanelMembership")
	p := newPanel(t, panelPool{tracer: gate}, nil)
	t.Cleanup(gate.open)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	const code = "second-invite-of-b"
	_, err := p.raw.Exec(context.Background(),
		`INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
		 VALUES ('owner-b@example.com', $1, 'tenant_admin', $2, $3, $4)`,
		p.tenantID, verifycode.HashToken(code), time.Now().Add(time.Hour), a.userID)
	require.NoError(t, err)
	acceptURL := p.srv.URL + inviteAcceptPath
	browser := newBrowser(t)
	form := acceptForm(t, browser, acceptURL, code)
	form.Set("password", tfTestPassword)

	accept := postAsync(t, browser, acceptURL, form, true)
	waitFor(t, gate.reached, "the accept is about to write the membership")
	remove := postAsync(t, a.client, removeMemberURL(p.srv.URL, p.tenantID, b.membershipID), url.Values{"_csrf": {a.csrf}}, false)
	removeStatus, ended := waitForLock(t, p.raw, remove)
	gate.open()
	acceptStatus := <-accept
	if !ended {
		removeStatus = <-remove
	}

	assert.Equal(t, []int{http.StatusSeeOther, http.StatusSeeOther}, []int{acceptStatus, removeStatus})
}

// Control: the same order with a write that does not lock the tenant row.
func TestGuard_control_should_remove_the_member_when_the_member_sends_an_invite_at_that_moment(t *testing.T) {
	member, removeStatus, writeStatus := removeDuringWrite(t, "INSERT INTO control_panel_invitations", "/team/invite",
		url.Values{"email": {"second-address@example.com"}, "role": {"tenant_admin"}})

	assert.False(t, member, "B is still an owner: remove %d, write %d", removeStatus, writeStatus)
}
