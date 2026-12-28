//go:build integration

package players_test

// Sign-in and sign-out while the database fails or the browser disconnects,
// and an invite for an account that exists.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/verifycode"
)

const accountTestBackupCode = "abcde-23456"

func execSQL(t *testing.T, raw *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	_, err := raw.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

// failWrites makes each write of the kind to the table run body first.
func failWrites(t *testing.T, raw *pgxpool.Pool, kind, table, body string) {
	t.Helper()
	execSQL(t, raw, `CREATE FUNCTION test_fault() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+body+` RETURN NEW; END $$`)
	execSQL(t, raw, `CREATE TRIGGER test_fault BEFORE `+kind+` ON `+table+` FOR EACH ROW EXECUTE FUNCTION test_fault()`)
}

func openAccountSessions(t *testing.T, raw *pgxpool.Pool) int {
	t.Helper()
	var n int
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT count(*) FROM player_account_sessions WHERE revoked_at IS NULL`).Scan(&n))
	return n
}

func TestAccountTwoFactorChallenge_should_not_use_up_the_code_when_the_session_is_not_saved(t *testing.T) {
	const email = "player@example.com"
	for name, code := range map[string]func(t *testing.T, secret string) string{
		"code of the authenticator": totpNow,
		"backup code":               func(*testing.T, string) string { return accountTestBackupCode },
	} {
		t.Run(name, func(t *testing.T) {
			srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
			createVerifiedAccount(t, raw, email)
			secret := enrollTwoFactor(t, raw, cipher, email)
			execSQL(t, raw, `INSERT INTO player_account_totp_backup_codes (player_account_id, code_hash)
				SELECT id, $2 FROM player_accounts WHERE email = $1`, email, twofactor.HashBackupCode(accountTestBackupCode))
			browser, csrf := challengeBrowser(t, srv.URL, email)
			failWrites(t, raw, "INSERT", "player_account_sessions", `RAISE EXCEPTION 'no writes';`)
			failed, err := postCode(browser, srv.URL, csrf, code(t, secret), false)
			require.NoError(t, err)
			execSQL(t, raw, `DROP TRIGGER test_fault ON player_account_sessions`)

			again, err := postCode(browser, srv.URL, csrf, code(t, secret), false)

			require.NoError(t, err)
			assert.Equal(t, []int{http.StatusInternalServerError, http.StatusSeeOther}, []int{failed, again})
			assert.True(t, opensAccountHome(t, browser, srv.URL))
		})
	}
}

func TestAccountLogout_should_say_so_when_the_session_did_not_end(t *testing.T) {
	srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, "player@example.com")
	browser, csrf := signedInBrowser(t, srv.URL, "player@example.com")
	failWrites(t, raw, "UPDATE", "player_account_sessions", `RAISE EXCEPTION 'no writes';`)

	resp, _ := tfPostForm(t, browser, srv.URL+accountBasePath+"/logout", url.Values{"_csrf": {csrf}})

	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.NotNil(t, jarCookie(t, browser, srv.URL, accountSessionCookieName), "the person cannot try again without the cookie")
}

func TestAccountLogout_should_end_the_session_when_the_browser_disconnects(t *testing.T) {
	srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, "player@example.com")
	browser, csrf := signedInBrowser(t, srv.URL, "player@example.com")
	failWrites(t, raw, "UPDATE", "player_account_sessions", `PERFORM pg_sleep(1);`)
	browser.Timeout = 300 * time.Millisecond

	_, err := browser.PostForm(srv.URL+accountBasePath+"/logout", url.Values{"_csrf": {csrf}})

	require.Error(t, err, "the browser did not disconnect")
	assert.Eventually(t, func() bool { return openAccountSessions(t, raw) == 0 }, 4*time.Second, 50*time.Millisecond)
}

func TestAccountSession_should_not_read_as_signed_out_when_the_database_fails(t *testing.T) {
	srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, "player@example.com")
	browser, _ := signedInBrowser(t, srv.URL, "player@example.com")
	execSQL(t, raw, `ALTER TABLE player_account_sessions RENAME TO player_account_sessions_gone`)

	resp, err := browser.Get(srv.URL + accountHomePath)

	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestAccountTwoFactorConfirm_should_say_how_to_get_new_backup_codes_after_a_double_click(t *testing.T) {
	const email = "player@example.com"
	srv, raw, cipher := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	browser, csrf := signedInBrowser(t, srv.URL, email)
	confirmTwoFactor(t, raw, cipher, srv.URL, email, browser, csrf)
	secret, _, found := storedTwoFactor(t, raw, cipher, email)
	require.True(t, found)

	resp, body := tfPostForm(t, browser, srv.URL+twoFactorConfirmPath,
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "If you did not save your backup codes")
}

func TestInviteAccept(t *testing.T) {
	const code = "invite-code-of-the-player"
	accept := func(t *testing.T, email string) (location string, signedIn bool, players int) {
		t.Helper()
		srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
		createVerifiedAccount(t, raw, "known@example.com")
		var tenantID, projectID int64
		require.NoError(t, raw.QueryRow(t.Context(), `INSERT INTO tenants (name) VALUES ('studio') RETURNING id`).Scan(&tenantID))
		require.NoError(t, raw.QueryRow(t.Context(),
			`INSERT INTO projects (tenant_id, name) VALUES ($1, 'game') RETURNING id`, tenantID).Scan(&projectID))
		execSQL(t, raw, `WITH u AS (INSERT INTO control_panel_users (email, password_hash) VALUES ('admin@example.com', 'x') RETURNING id)
			INSERT INTO player_invitations (tenant_id, project_id, email, code_hash, expires_at, invited_by_user_id)
			SELECT $1, $2, $3, $4, now() + interval '1 day', id FROM u`, tenantID, projectID, email, verifycode.HashToken(code))
		browser := newBrowser(t)

		resp, body := tfPostForm(t, browser, fmt.Sprintf("%s/v1/players/p/%d/invite/accept", srv.URL, projectID),
			url.Values{"_csrf": {primeCSRF(t, browser, srv.URL)}, "code": {code}, "password": {tfTestPassword}})

		require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
		require.NoError(t, raw.QueryRow(t.Context(),
			`SELECT count(*) FROM project_players WHERE project_id = $1 AND player_account_id IS NOT NULL`, projectID).Scan(&players))
		return resp.Header.Get("Location"), jarCookie(t, browser, srv.URL, accountSessionCookieName) != nil, players
	}

	t.Run("should link an account that exists, and ask for the sign-in", func(t *testing.T) {
		location, signedIn, players := accept(t, "known@example.com")

		assert.Equal(t, []any{false, 1}, []any{signedIn, players})
		assert.Contains(t, location, accountBasePath+"/login")
	})
	t.Run("should sign in to an account that it makes", func(t *testing.T) {
		location, signedIn, players := accept(t, "new@example.com")

		assert.Equal(t, []any{accountHomePath, true, 1}, []any{location, signedIn, players})
	})
}

// verifyAfter signs in to an account with no verified address, runs change, and
// sends the correct code. It returns the page that comes next.
func verifyAfter(t *testing.T, change string) (location string, signedIn bool) {
	t.Helper()
	const email, code = "new@example.com", "12345678"
	srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, email)
	salt, err := verifycode.NewSalt()
	require.NoError(t, err)
	execSQL(t, raw, `UPDATE player_accounts SET session_epoch = 3, email_verified_at = NULL, email_verification_code_hash = $1,
		email_verification_salt = $2, email_verification_expires_at = now() + interval '10 minutes',
		email_verification_last_sent_at = now()`, verifycode.HashCode([]byte(testEmailVerifySigningKey), salt, code), salt)
	browser := newBrowser(t)
	csrf := primeCSRF(t, browser, srv.URL)
	resp, _ := tfPostForm(t, browser, srv.URL+accountBasePath+"/login", loginForm(email, csrf))
	require.Equal(t, accountBasePath+"/verify", resp.Header.Get("Location"))
	execSQL(t, raw, change)

	resp, _ = tfPostForm(t, browser, srv.URL+accountBasePath+"/verify", url.Values{"_csrf": {csrf}, "code": {code}})

	return resp.Header.Get("Location"), jarCookie(t, browser, srv.URL, accountSessionCookieName) != nil
}

func TestAccountVerify_should_give_no_session_after_a_password_reset(t *testing.T) {
	location, signedIn := verifyAfter(t, `UPDATE player_accounts SET session_epoch = session_epoch + 1`)

	assert.Equal(t, []any{accountBasePath + "/login", false}, []any{location, signedIn})
}

func TestAccountVerify_should_sign_in_an_account_that_had_an_earlier_reset(t *testing.T) {
	location, signedIn := verifyAfter(t, `SELECT 1`)

	assert.Equal(t, []any{accountHomePath, true}, []any{location, signedIn})
}
