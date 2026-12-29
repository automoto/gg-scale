//go:build integration

// e2e:bucket b

package controlpanel_test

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

func waitForSleep(t *testing.T, raw *pgxpool.Pool) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := raw.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event = 'PgSleep'`).Scan(&n)
		return err == nil && n > 0
	}, 8*time.Second, 5*time.Millisecond)
}

type statusAnswer struct {
	status int
	err    error
}

// The owner signs in with a code in one browser and turns two-factor off in
// another one, with a different valid backup code.
func TestTwoFactor_sign_in_and_turn_off_should_not_deadlock(t *testing.T) {
	const email, other = "owner@example.com", "bbbbb-bbbbb"
	s := startSSOPanel(t)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	userID := createVerifiedUser(t, s.raw, email)
	settings, csrf := s.passwordSession(t, email, userID)
	secret := enrollTwoFactor(t, s.raw, cipher, userID, email)
	signIn := challengeBrowser(t, s.url, email)
	failWrites(t, s.raw, "UPDATE", "control_panel_user_totp",
		`IF NEW.last_used_step <> OLD.last_used_step THEN PERFORM pg_sleep(1); END IF;`)

	first := make(chan statusAnswer, 1)
	code := totpNow(t, secret)
	go func() {
		st, err := postCode(signIn, s.url, code, false)
		first <- statusAnswer{st, err}
	}()
	waitForSleep(t, s.raw)
	resp, body := tfPostForm(t, settings, s.url+"/v1/control-panel/account/2fa/disable",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {code}})
	got := <-first
	require.NoError(t, got.err)

	assert.Zero(t, s.count(t, `SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`))
	assert.Equal(t, http.StatusSeeOther, got.status)
	assert.Less(t, resp.StatusCode, 500, string(body))
}

func TestLogout_should_sign_out_on_a_second_click(t *testing.T) {
	const email = "owner@example.com"
	s := startSSOPanel(t)
	userID := createVerifiedUser(t, s.raw, email)
	c, csrf := s.passwordSession(t, email, userID)
	failWrites(t, s.raw, "UPDATE", "control_panel_sessions", `IF NEW.revoked_at IS NOT NULL THEN PERFORM pg_sleep(1); END IF;`)
	form := url.Values{"_csrf": {csrf}}
	first := make(chan statusAnswer, 1)
	go func() {
		st, err := post(c, s.url+"/v1/control-panel/logout", form)
		first <- statusAnswer{st, err}
	}()
	waitForSleep(t, s.raw)
	resp, body := tfPostForm(t, c, s.url+"/v1/control-panel/logout", form)
	got := <-first
	require.NoError(t, got.err)

	assert.Zero(t, s.count(t, `SELECT count(*) FROM control_panel_sessions WHERE revoked_at IS NULL`))
	assert.Equal(t, []int{http.StatusSeeOther, http.StatusSeeOther}, []int{got.status, resp.StatusCode}, string(body))
}

func TestTwoFactor_correct_codes_should_not_count_as_wrong_when_no_session_is_saved(t *testing.T) {
	const email = "owner@example.com"
	s := startSSOPanel(t)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	userID := createVerifiedUser(t, s.raw, email)
	secret := enrollTwoFactor(t, s.raw, cipher, userID, email)
	browser := challengeBrowser(t, s.url, email)
	failWrites(t, s.raw, "INSERT", "control_panel_sessions", `RAISE EXCEPTION 'no writes';`)
	for range twofactor.MaxAttempts {
		st, err := postCode(browser, s.url, totpNow(t, secret), false)
		require.NoError(t, err)
		require.Equal(t, http.StatusInternalServerError, st)
	}
	execSQL(t, s.raw, `DROP TRIGGER test_fault ON control_panel_sessions`)

	st, err := postCode(browser, s.url, totpNow(t, secret), false)
	require.NoError(t, err)

	assert.Equal(t, http.StatusSeeOther, st)
}
