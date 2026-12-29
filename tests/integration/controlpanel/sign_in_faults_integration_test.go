//go:build integration

// e2e:bucket b

package controlpanel_test

// Sign-in and sign-out while the database fails or the browser disconnects.

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/twofactor"
)

const panelTestBackupCode = "abcde-23456"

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

func TestTwoFactorChallenge_should_not_use_up_the_code_when_the_session_is_not_saved(t *testing.T) {
	const email = "owner@example.com"
	for name, code := range map[string]func(t *testing.T, secret string) string{
		"code of the authenticator": totpNow,
		"backup code":               func(*testing.T, string) string { return panelTestBackupCode },
	} {
		t.Run(name, func(t *testing.T) {
			s := startSSOPanel(t)
			cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
			require.NoError(t, err)
			userID := createVerifiedUser(t, s.raw, email)
			secret := enrollTwoFactor(t, s.raw, cipher, userID, email)
			execSQL(t, s.raw, `INSERT INTO control_panel_user_totp_backup_codes (control_panel_user_id, code_hash) VALUES ($1, $2)`,
				userID, twofactor.HashBackupCode(panelTestBackupCode))
			browser := challengeBrowser(t, s.url, email)
			failWrites(t, s.raw, "INSERT", "control_panel_sessions", `RAISE EXCEPTION 'no writes';`)
			failed, err := postCode(browser, s.url, code(t, secret), false)
			require.NoError(t, err)
			execSQL(t, s.raw, `DROP TRIGGER test_fault ON control_panel_sessions`)

			again, err := postCode(browser, s.url, code(t, secret), false)

			require.NoError(t, err)
			assert.Equal(t, []int{http.StatusInternalServerError, http.StatusSeeOther}, []int{failed, again})
			assert.NotNil(t, jarCookie(t, browser, s.url, sessionCookieName))
		})
	}
}

func TestLogout_should_say_so_when_the_session_did_not_end(t *testing.T) {
	s := startSSOPanel(t)
	userID := createVerifiedUser(t, s.raw, "owner@example.com")
	browser, csrf := s.passwordSession(t, "owner@example.com", userID)
	failWrites(t, s.raw, "UPDATE", "control_panel_sessions", `RAISE EXCEPTION 'no writes';`)

	resp, _ := tfPostForm(t, browser, s.url+pathControlPanel+"/logout", url.Values{"_csrf": {csrf}})

	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.NotNil(t, jarCookie(t, browser, s.url, sessionCookieName), "the person cannot try again without the cookie")
}

func TestLogout_should_end_the_session_when_the_browser_disconnects(t *testing.T) {
	s := startSSOPanel(t)
	userID := createVerifiedUser(t, s.raw, "owner@example.com")
	browser, csrf := s.passwordSession(t, "owner@example.com", userID)
	failWrites(t, s.raw, "UPDATE", "control_panel_sessions", `PERFORM pg_sleep(1);`)
	browser.Timeout = 300 * time.Millisecond

	_, err := browser.PostForm(s.url+pathControlPanel+"/logout", url.Values{"_csrf": {csrf}})

	require.Error(t, err, "the browser did not disconnect")
	assert.Eventually(t, func() bool {
		return s.count(t, `SELECT count(*) FROM control_panel_sessions WHERE control_panel_user_id = $1 AND revoked_at IS NULL`, userID) == 0
	}, 4*time.Second, 50*time.Millisecond)
}

func TestSession_should_not_read_as_signed_out_when_the_database_fails(t *testing.T) {
	s := startSSOPanel(t)
	userID := createVerifiedUser(t, s.raw, "owner@example.com")
	browser, _ := s.passwordSession(t, "owner@example.com", userID)
	execSQL(t, s.raw, `ALTER TABLE control_panel_sessions RENAME TO control_panel_sessions_gone`)

	resp, _ := browserGet(t, browser, s.url+pathControlPanelAccount)

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestTwoFactorConfirm_should_say_how_to_get_new_backup_codes_after_a_double_click(t *testing.T) {
	const email = "owner@example.com"
	s := startSSOPanel(t)
	userID := createVerifiedUser(t, s.raw, email)
	browser, csrf := s.passwordSession(t, email, userID)
	startTwoFactorSetup(t, browser, s.url, csrf)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	secret, _, found := storedTwoFactor(t, s.raw, cipher, userID)
	require.True(t, found)
	form := url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}}
	resp, body := tfPostForm(t, browser, s.url+twoFactorConfirmPath, form)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	resp, body = tfPostForm(t, browser, s.url+twoFactorConfirmPath, form)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "If you did not save your backup codes")
}

func TestVerify_should_give_no_session_after_a_password_reset(t *testing.T) {
	srvURL, raw := verifyServer(t)
	browser, userID := pendingVerification(t, srvURL, raw, "owner@example.com", "12345678")
	execSQL(t, raw, `UPDATE control_panel_users SET session_epoch = session_epoch + 1 WHERE id = $1`, userID)

	resp, _ := tfPostForm(t, browser, srvURL+pathControlPanel+"/verify", url.Values{"code": {"12345678"}})

	assert.Equal(t, pathControlPanel+"/login", resp.Header.Get("Location"))
	assert.Nil(t, jarCookie(t, browser, srvURL, sessionCookieName))
}
