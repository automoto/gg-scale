//go:build integration

// e2e:bucket a

package controlpanel_test

// An unlink takes the user row and then the connection row. A request that
// uses the provider account must take them in the same order: if not, the two
// deadlock and the unlink of the owner can fail.

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/verifycode"
)

func TestProviderAccount_should_wait_for_the_user_before_it_locks_the_connection(t *testing.T) {
	const email = "linked@example.com"
	tests := []struct {
		name  string
		start func(t *testing.T, s ssoPanel, c *http.Client) (*http.Response, string)
	}{
		{"sign-in", func(t *testing.T, s ssoPanel, c *http.Client) (*http.Response, string) {
			return tfPostForm(t, c, s.url+ssoLoginStart, url.Values{})
		}},
		{"invite accept", func(t *testing.T, s ssoPanel, c *http.Client) (*http.Response, string) {
			s.createInvite(t, createVerifiedUser(t, s.raw, "inviter@example.com"), email, "invite-code")
			form := acceptForm(t, c, s.url+inviteAcceptPath, "invite-code")
			return tfPostForm(t, c, s.url+inviteAcceptPath+"/sso/google/start", form)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := startSSOPanel(t)
			userID := createVerifiedUser(t, s.raw, email)
			s.addConnection(t, userID, "google", "g-linked")
			s.setGoogleUser("g-linked", email)
			c := newBrowser(t)
			resp, body := tc.start(t, s, c)
			require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
			resp, _ = browserGet(t, c, resp.Header.Get("Location"))
			callback := resp.Header.Get("Location")
			hold, err := s.raw.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = hold.Rollback(ctx) }()
			_, err = hold.Exec(ctx, `SELECT 1 FROM control_panel_users WHERE id = $1 FOR UPDATE`, userID)
			require.NoError(t, err)

			done := make(chan int, 1)
			go func() {
				resp, err := c.Get(callback)
				if err != nil {
					done <- 0
					return
				}
				_ = resp.Body.Close()
				done <- resp.StatusCode
			}()
			_, ended := waitForLock(t, s.raw, done)
			require.False(t, ended, "the request must wait for the user row")
			_, err = hold.Exec(ctx,
				`SELECT 1 FROM control_panel_user_connections WHERE control_panel_user_id = $1 FOR UPDATE NOWAIT`, userID)
			require.NoError(t, hold.Rollback(ctx))

			assert.NoError(t, err, "the waiting request holds the connection row")
			assert.Equal(t, http.StatusSeeOther, <-done)
		})
	}
}

func TestInviteAccept_should_be_refused_when_the_user_is_disabled_while_it_waits(t *testing.T) {
	const email = "linked@example.com"
	ctx := context.Background()
	s := startSSOPanel(t)
	userID := createVerifiedUser(t, s.raw, email)
	s.addConnection(t, userID, "google", "g-linked")
	s.setGoogleUser("g-linked", email)
	inviter := createVerifiedUser(t, s.raw, "inviter@example.com")
	_, err := s.raw.Exec(ctx, `WITH t AS (INSERT INTO tenants (name) VALUES ('studio') RETURNING id)
		INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
		SELECT $1, id, 'tenant_admin', $2, now() + interval '1 hour', $3 FROM t`, email, verifycode.HashToken("invite-code"), inviter)
	require.NoError(t, err)
	c := newBrowser(t)
	form := acceptForm(t, c, s.url+inviteAcceptPath, "invite-code")
	resp, body := tfPostForm(t, c, s.url+inviteAcceptPath+"/sso/google/start", form)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	resp, _ = browserGet(t, c, resp.Header.Get("Location"))
	callback := resp.Header.Get("Location")
	disable, err := s.raw.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = disable.Rollback(ctx) }()
	_, err = disable.Exec(ctx, `UPDATE control_panel_users SET disabled_at = now() WHERE id = $1`, userID)
	require.NoError(t, err)

	done := make(chan int, 1)
	go func() {
		resp, err := c.Get(callback)
		if err != nil {
			done <- 0
			return
		}
		_ = resp.Body.Close()
		done <- resp.StatusCode
	}()
	_, ended := waitForLock(t, s.raw, done)
	require.False(t, ended, "the request must wait for the user row")
	require.NoError(t, disable.Commit(ctx))
	<-done

	var n int
	require.NoError(t, s.raw.QueryRow(ctx,
		`SELECT count(*) FROM control_panel_memberships WHERE control_panel_user_id = $1`, userID).Scan(&n))
	assert.Zero(t, n, "a disabled user accepted an invite")
}
