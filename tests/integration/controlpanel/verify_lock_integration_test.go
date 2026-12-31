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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// verifyServer serves the control panel on a new database.
func verifyServer(t *testing.T) (string, *pgxpool.Pool) {
	t.Helper()
	pool, raw := startTwoFactorDB(t)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey)}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv.URL, raw
}

// pendingVerification signs in a user whose email is not verified, so the
// browser has the verify cookie. It stores code as the live email code.
func pendingVerification(t *testing.T, srvURL string, raw *pgxpool.Pool, email, code string) (*http.Client, int64) {
	t.Helper()
	ctx := context.Background()
	userID := createVerifiedUser(t, raw, email)
	_, err := raw.Exec(ctx, `UPDATE control_panel_users SET email_verified_at = NULL WHERE id = $1`, userID)
	require.NoError(t, err)
	c := newBrowser(t)
	resp, _ := tfPostForm(t, c, srvURL+tfLoginPath, loginForm(email))
	require.Equal(t, pathControlPanel+"/verify", resp.Header.Get("Location"))
	salt, err := verifycode.NewSalt()
	require.NoError(t, err)
	_, err = raw.Exec(ctx,
		`UPDATE control_panel_users
		 SET email_verification_code_hash = $1, email_verification_salt = $2,
		     email_verification_expires_at = now() + interval '15 minutes'
		 WHERE id = $3`,
		verifycode.HashCode([]byte(testEmailVerifySigningKey), salt, code), salt, userID)
	require.NoError(t, err)
	return c, userID
}

func userVerified(t *testing.T, raw *pgxpool.Pool, userID int64) bool {
	t.Helper()
	var verified bool
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT email_verified_at IS NOT NULL FROM control_panel_users WHERE id = $1`, userID).Scan(&verified))
	return verified
}

// The row is as 20 wrong codes and 24 hours leave it: the lifetime count at
// the cap and a lock that is in the past.
func TestControlPanelVerify_should_accept_the_correct_code_after_the_lock_ended(t *testing.T) {
	srvURL, raw := verifyServer(t)
	code, err := verifycode.GenerateCode()
	require.NoError(t, err)
	c, userID := pendingVerification(t, srvURL, raw, "locked@example.com", code)
	_, err = raw.Exec(context.Background(),
		`UPDATE control_panel_users
		 SET email_verification_lifetime_attempts = $1,
		     email_verification_locked_until = now() - interval '1 minute'
		 WHERE id = $2`, verifycode.MaxLifetimeAttempts, userID)
	require.NoError(t, err)

	resp, _ := tfPostForm(t, c, srvURL+pathControlPanel+"/verify", url.Values{"code": {code}})

	assert.Equal(t, []any{http.StatusSeeOther, true}, []any{resp.StatusCode, userVerified(t, raw, userID)})
}

func TestControlPanelVerify_code_format(t *testing.T) {
	srvURL, raw := verifyServer(t)

	// A code from before the change to 8 digits: its hash is in the row, and
	// it is refused. The person asks for a new code.
	t.Run("should_refuse_a_6_digit_code_that_matches_the_stored_hash", func(t *testing.T) {
		c, userID := pendingVerification(t, srvURL, raw, "old-code@example.com", "123456")

		resp, body := tfPostForm(t, c, srvURL+pathControlPanel+"/verify", url.Values{"code": {"123456"}})

		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		assert.Contains(t, body, "Enter the 8-digit code from your email.")
		assert.False(t, userVerified(t, raw, userID))
	})

	t.Run("should_accept_a_code_that_starts_with_zeros", func(t *testing.T) {
		c, userID := pendingVerification(t, srvURL, raw, "zeros@example.com", "00012345")

		resp, _ := tfPostForm(t, c, srvURL+pathControlPanel+"/verify", url.Values{"code": {"00012345"}})

		assert.Equal(t, []any{http.StatusSeeOther, true}, []any{resp.StatusCode, userVerified(t, raw, userID)})
	})
}
