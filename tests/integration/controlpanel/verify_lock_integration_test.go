//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// The row is as 20 wrong codes and 24 hours leave it: the lifetime count at
// the cap and a lock that is in the past.
func TestControlPanelVerify_should_accept_the_correct_code_after_the_lock_ended(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, VerifySigningKey: []byte(testEmailVerifySigningKey)}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	userID := createVerifiedUser(t, raw, "locked@example.com")
	_, err = raw.Exec(ctx, `UPDATE control_panel_users SET email_verified_at = NULL WHERE id = $1`, userID)
	require.NoError(t, err)
	c := newBrowser(t)
	resp, _ := tfPostForm(t, c, srv.URL+tfLoginPath, loginForm("locked@example.com"))
	require.Equal(t, pathControlPanel+"/verify", resp.Header.Get("Location"))
	salt, err := verifycode.NewSalt()
	require.NoError(t, err)
	_, err = raw.Exec(ctx,
		`UPDATE control_panel_users
		 SET email_verification_code_hash = $1, email_verification_salt = $2,
		     email_verification_expires_at = now() + interval '15 minutes',
		     email_verification_lifetime_attempts = $3,
		     email_verification_locked_until = now() - interval '1 minute'
		 WHERE id = $4`,
		verifycode.HashCode([]byte(testEmailVerifySigningKey), salt, "123456"), salt, verifycode.MaxLifetimeAttempts, userID)
	require.NoError(t, err)

	resp, _ = tfPostForm(t, c, srv.URL+pathControlPanel+"/verify", url.Values{"code": {"123456"}})

	var verified bool
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT email_verified_at IS NOT NULL FROM control_panel_users WHERE id = $1`, userID).Scan(&verified))
	assert.Equal(t, []any{http.StatusSeeOther, true}, []any{resp.StatusCode, verified})
}
