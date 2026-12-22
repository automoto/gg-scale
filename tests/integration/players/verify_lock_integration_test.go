//go:build integration

package players_test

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

	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// verifyServer serves the player website on a new database.
func verifyServer(t *testing.T) (string, *pgxpool.Pool) {
	t.Helper()
	pool, raw := startPlayersDB(t)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount("/v1/players", players.New(players.Deps{Pool: pool, Mailer: noopMailer, MailFrom: "noreply@test", Config: players.Config{Mount: true}, VerifySigningKey: []byte(testEmailVerifySigningKey)}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv.URL, raw
}

// pendingVerification signs in a player account whose email is not verified,
// so the browser has the verify cookie. It stores code as the live email
// code and returns the CSRF token of the browser.
func pendingVerification(t *testing.T, srvURL string, raw *pgxpool.Pool, email, code string) (*http.Client, string) {
	t.Helper()
	ctx := context.Background()
	createVerifiedAccount(t, raw, email)
	_, err := raw.Exec(ctx, `UPDATE player_accounts SET email_verified_at = NULL WHERE email = $1`, email)
	require.NoError(t, err)
	c := newBrowser(t)
	csrf := primeCSRF(t, c, srvURL)
	resp, _ := tfPostForm(t, c, srvURL+accountBasePath+"/login", loginForm(email, csrf))
	require.Equal(t, accountBasePath+"/verify", resp.Header.Get("Location"))
	salt, err := verifycode.NewSalt()
	require.NoError(t, err)
	_, err = raw.Exec(ctx,
		`UPDATE player_accounts
		 SET email_verification_code_hash = $1, email_verification_salt = $2,
		     email_verification_expires_at = now() + interval '15 minutes'
		 WHERE email = $3`,
		verifycode.HashCode([]byte(testEmailVerifySigningKey), salt, code), salt, email)
	require.NoError(t, err)
	return c, csrf
}

func accountVerified(t *testing.T, raw *pgxpool.Pool, email string) bool {
	t.Helper()
	var verified bool
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT email_verified_at IS NOT NULL FROM player_accounts WHERE email = $1`, email).Scan(&verified))
	return verified
}

// The row is as 20 wrong codes and 24 hours leave it: the lifetime count at
// the cap and a lock that is in the past.
func TestPlayerAccountVerify_should_accept_the_correct_code_after_the_lock_ended(t *testing.T) {
	srvURL, raw := verifyServer(t)
	const email = "locked@example.com"
	code, err := verifycode.GenerateCode()
	require.NoError(t, err)
	c, csrf := pendingVerification(t, srvURL, raw, email, code)
	_, err = raw.Exec(context.Background(),
		`UPDATE player_accounts
		 SET email_verification_lifetime_attempts = $1,
		     email_verification_locked_until = now() - interval '1 minute'
		 WHERE email = $2`, verifycode.MaxLifetimeAttempts, email)
	require.NoError(t, err)

	resp, _ := tfPostForm(t, c, srvURL+accountBasePath+"/verify", url.Values{"_csrf": {csrf}, "code": {code}})

	assert.Equal(t, []any{http.StatusSeeOther, true}, []any{resp.StatusCode, accountVerified(t, raw, email)})
}

func TestPlayerAccountVerify_code_format(t *testing.T) {
	srvURL, raw := verifyServer(t)

	// A code from before the change to 8 digits: its hash is in the row, and
	// it is refused. The person asks for a new code.
	t.Run("should_refuse_a_6_digit_code_that_matches_the_stored_hash", func(t *testing.T) {
		const email = "old-code@example.com"
		c, csrf := pendingVerification(t, srvURL, raw, email, "123456")

		resp, body := tfPostForm(t, c, srvURL+accountBasePath+"/verify", url.Values{"_csrf": {csrf}, "code": {"123456"}})

		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		assert.Contains(t, body, "Enter the 8-digit code from your email.")
		assert.False(t, accountVerified(t, raw, email))
	})

	t.Run("should_accept_a_code_that_starts_with_zeros", func(t *testing.T) {
		const email = "zeros@example.com"
		c, csrf := pendingVerification(t, srvURL, raw, email, "00012345")

		resp, _ := tfPostForm(t, c, srvURL+accountBasePath+"/verify", url.Values{"_csrf": {csrf}, "code": {"00012345"}})

		assert.Equal(t, []any{http.StatusSeeOther, true}, []any{resp.StatusCode, accountVerified(t, raw, email)})
	})
}
