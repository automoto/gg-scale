//go:build integration

package players_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// The row is as 20 wrong codes and 24 hours leave it: the lifetime count at
// the cap and a lock that is in the past.
func TestPlayerAccountVerify_should_accept_the_correct_code_after_the_lock_ended(t *testing.T) {
	pool, raw := startPlayersDB(t)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount("/v1/players", players.New(players.Deps{Pool: pool, Mailer: noopMailer, MailFrom: "noreply@test", Config: players.Config{Mount: true}, VerifySigningKey: []byte(testEmailVerifySigningKey)}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	const email = "locked@example.com"
	createVerifiedAccount(t, raw, email)
	_, err = raw.Exec(ctx, `UPDATE player_accounts SET email_verified_at = NULL WHERE email = $1`, email)
	require.NoError(t, err)
	c := newBrowser(t)
	csrf := primeCSRF(t, c, srv.URL)
	resp, _ := tfPostForm(t, c, srv.URL+accountBasePath+"/login", loginForm(email, csrf))
	require.Equal(t, accountBasePath+"/verify", resp.Header.Get("Location"))
	salt, err := verifycode.NewSalt()
	require.NoError(t, err)
	_, err = raw.Exec(ctx,
		`UPDATE player_accounts
		 SET email_verification_code_hash = $1, email_verification_salt = $2,
		     email_verification_expires_at = now() + interval '15 minutes',
		     email_verification_lifetime_attempts = $3,
		     email_verification_locked_until = now() - interval '1 minute'
		 WHERE email = $4`,
		verifycode.HashCode([]byte(testEmailVerifySigningKey), salt, "123456"), salt, verifycode.MaxLifetimeAttempts, email)
	require.NoError(t, err)

	resp, _ = tfPostForm(t, c, srv.URL+accountBasePath+"/verify", url.Values{"_csrf": {csrf}, "code": {"123456"}})

	var verified bool
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT email_verified_at IS NOT NULL FROM player_accounts WHERE email = $1`, email).Scan(&verified))
	assert.Equal(t, []any{http.StatusSeeOther, true}, []any{resp.StatusCode, verified})
}
