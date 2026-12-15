//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/mailer"
)

// latestVerifyCode returns the code from the most recent verification email,
// skipping any "account exists" notice that carries no code.
func latestVerifyCode(t *testing.T, rec *mailer.Recorder) string {
	t.Helper()
	for i := len(rec.Sent) - 1; i >= 0; i-- {
		if strings.Contains(rec.Sent[i].Body, "code is ") {
			return extractVerifyToken(t, rec.Sent[i].Body)
		}
	}
	t.Fatalf("no verification code email found in %d messages", len(rec.Sent))
	return ""
}

// AUTH-1: an attacker who pre-registers a victim's email must not keep their
// password once the victim signs up and verifies.
func TestAuthSignup_should_refuse_first_password_after_second_signup_and_verify(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "prehijack")
	srv, rec := newFullStackServer(t, c)
	email := "victim@example.test"
	attackerPW, victimPW := "attacker-password-1", "victim-password-2"

	// 1. Attacker pre-registers the victim's email.
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "prehijack",
		map[string]string{"email": email, "password": attackerPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	// 2. The victim signs up later with their own password.
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "prehijack",
		map[string]string{"email": email, "password": victimPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	// 3. The victim verifies with the newest code.
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "prehijack",
		map[string]string{"email": email, "code": latestVerifyCode(t, rec), "password": victimPW})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	// 4. The attacker's password must not work; the victim's must.
	assert.Equal(t, http.StatusUnauthorized, loginStatus(t, srv.URL, "prehijack", email, attackerPW),
		"attacker's pre-registered password still logs in")
	assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "prehijack", email, victimPW),
		"victim cannot log in with their own password")
}

// A duplicate signup for an already-verified account must never change its
// password — otherwise anyone could reset a real account to a chosen password.
func TestAuthSignup_should_not_overwrite_a_verified_account_password(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "verified-keep")
	srv, rec := newFullStackServer(t, c)
	email := "owner@example.test"
	ownerPW, attackerPW := "owner-password-1", "attacker-password-2"

	signupVerifiedPlayer(t, srv.URL, "verified-keep", rec, email, ownerPW)
	before := len(rec.Sent)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "verified-keep",
		map[string]string{"email": email, "password": attackerPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	// Any mail sent after the duplicate signup is a notice, never a code.
	for _, m := range rec.Sent[before:] {
		assert.NotContains(t, m.Body, "code is ", "duplicate signup on a verified account mailed a verification code")
	}
	assert.Equal(t, http.StatusUnauthorized, loginStatus(t, srv.URL, "verified-keep", email, attackerPW),
		"attacker overwrote a verified account's password")
	assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "verified-keep", email, ownerPW),
		"owner can no longer log in after a duplicate signup")
}

// At the player limit the answer must not show which addresses have a row.
// Signup makes no player, so it does not look at the limit; verify does.
func TestAuthSignup_should_answer_alike_at_the_player_limit(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "atcap")
	srv, rec := newFullStackServer(t, c)
	signupVerifiedPlayer(t, srv.URL, "atcap", rec, "known@example.test", "owner-password-1")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE tenants SET enforce_quotas = true, player_count = 1000000000 WHERE id = $1`, tenantID)
	require.NoError(t, err)

	var got []int
	for _, email := range []string{"known@example.test", "unknown@example.test"} {
		resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "atcap",
			map[string]string{"email": email, "password": "some-password-1"})
		got = append(got, resp.StatusCode)
	}

	assert.Equal(t, []int{http.StatusAccepted, http.StatusAccepted}, got)
}

// AUTH-1 residual: a victim who never signs up, but types the code that an
// attacker's signup mailed to them, must not verify the attacker's password.
// The password sent with the code is the one that counts.
func TestAuthVerify_should_set_the_password_sent_with_the_code_after_a_signup(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "residual")
	srv, rec := newFullStackServer(t, c)
	email := "victim@example.test"
	attackerPW, victimPW := "attacker-password-1", "victim-password-2"
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "residual",
		map[string]string{"email": email, "password": attackerPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "residual",
		map[string]string{"email": email, "code": latestVerifyCode(t, rec), "password": victimPW})

	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Equal(t, []int{http.StatusUnauthorized, http.StatusOK},
		[]int{loginStatus(t, srv.URL, "residual", email, attackerPW), loginStatus(t, srv.URL, "residual", email, victimPW)})
}

// A second signup by another caller must not stop the owner of the address:
// the owner's code and password still verify, and the other password is gone.
func TestAuthSignup_should_not_let_a_second_caller_block_a_pending_signup(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "rewrite")
	srv, rec := newFullStackServer(t, c)
	email := "owner@example.test"
	ownerPW, otherPW := "owner-password-1", "other-password-2"
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "rewrite",
		map[string]string{"email": email, "password": ownerPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	ownerCode, mails := latestVerifyCode(t, rec), len(rec.Sent)
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "rewrite",
		map[string]string{"email": email, "password": otherPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	require.Equal(t, mails, len(rec.Sent), "a signup inside the cooldown must not mail")

	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "rewrite",
		map[string]string{"email": email, "code": ownerCode, "password": ownerPW})

	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Equal(t, []int{http.StatusOK, http.StatusUnauthorized},
		[]int{loginStatus(t, srv.URL, "rewrite", email, ownerPW), loginStatus(t, srv.URL, "rewrite", email, otherPW)})
}

// The password is required: a code alone no longer verifies.
func TestAuthVerify_should_refuse_a_request_without_a_password(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "nopass")
	srv, rec := newFullStackServer(t, c)
	email := "nopass@example.test"
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "nopass",
		map[string]string{"email": email, "password": "owner-password-1"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "nopass",
		map[string]string{"email": email, "code": latestVerifyCode(t, rec)})

	assert.Equal(t, []any{http.StatusUnprocessableEntity, []int64{}}, []any{resp.StatusCode, emailHolders(t, c, email)}, string(body))
}

// For a player that has a password, a wrong password after a correct code
// spends the code's attempt budget, so a held code cannot be used to guess
// the password: once the budget is gone, even the right password is refused.
func TestAuthVerify_should_lock_after_repeated_wrong_passwords(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "wrongpass")
	srv, rec := newFullStackServer(t, c)
	email := "guess@example.test"
	owner := signupVerifiedPlayer(t, srv.URL, "wrongpass", rec, "owner@example.test", "owner-password-1")
	resp, body := authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "wrongpass", owner.AccessToken,
		map[string]string{"email": email})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := latestVerifyCode(t, rec)
	for i := 0; i < 5; i++ {
		resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/verify", "wrongpass", owner.AccessToken,
			map[string]string{"email": email, "code": code, "password": "guessed-password-" + strconv.Itoa(i)})
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	}

	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/verify", "wrongpass", owner.AccessToken,
		map[string]string{"email": email, "code": code, "password": "owner-password-1"})

	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(body))
}

// A player with a session asked for the victim's address with /v1/auth/link.
// The victim's signup and verify must not hand that session a verified
// account.
func TestAuthSignup_should_not_take_over_a_linked_pending_row(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "linksquat")
	srv, rec := newFullStackServer(t, c)
	email := "victim@example.test"
	tok, attackerID := anonymousLoginWithID(t, srv.URL, "linksquat")
	resp, body := linkEmail(t, srv.URL, "linksquat", tok, email, "attacker-password-1")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "linksquat",
		map[string]string{"email": email, "password": "victim-password-2"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "linksquat",
		map[string]string{"email": email, "code": latestVerifyCode(t, rec), "password": "victim-password-2"})

	var attackerRowVerified bool
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT email_verified_at IS NOT NULL FROM project_players WHERE id = $1`, attackerID).Scan(&attackerRowVerified))
	assert.False(t, attackerRowVerified, "the attacker's session now owns a verified account for the victim's email")
}

// Signup proves nothing about the address, so it must not end the email link
// that another player has in progress.
func TestAuthSignup_should_not_detach_a_pending_link(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "linkkeep")
	srv, rec := newFullStackServer(t, c)
	email := "player@example.test"
	tok, playerID := anonymousLoginWithID(t, srv.URL, "linkkeep")
	resp, body := linkEmail(t, srv.URL, "linkkeep", tok, email, "player-password-1")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := latestVerifyCode(t, rec)
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "linkkeep",
		map[string]string{"email": email, "password": "stranger-password-2"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/verify", "linkkeep", tok,
		map[string]string{"email": email, "code": code, "password": "player-password-1"})

	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out struct {
		PlayerID int64 `json:"player_id"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	assert.Equal(t, playerID, out.PlayerID)
}

// resetPassword runs password reset request and confirm for email with the
// code from the newest mail, and returns the status of the confirm.
func resetPassword(t *testing.T, srvURL, apiKey string, rec *mailer.Recorder, email, newPassword string) int {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, srvURL+"/v1/auth/password-reset", apiKey,
		map[string]string{"email": email})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)
	resp, _ = doJSON(t, http.MethodPost, srvURL+"/v1/auth/password-reset/confirm", apiKey,
		map[string]string{"email": email, "code": code, "new_password": newPassword})
	return resp.StatusCode
}

// A session alone must never set sign-in credentials on a player that has an
// owner. Link refuses such a player and changes nothing.
func TestAuthLink_should_refuse_a_player_that_has_an_owner(t *testing.T) {
	cases := map[string]func(t *testing.T, c *cluster, srvURL string, rec *mailer.Recorder) (token string, id int64){
		"a_verified_signup_player": func(t *testing.T, _ *cluster, srvURL string, rec *mailer.Recorder) (string, int64) {
			sess := signupVerifiedPlayer(t, srvURL, "owned", rec, "first@example.test", "start-password-1")
			return sess.AccessToken, sess.PlayerID
		},
		"an_invited_player_with_an_account_and_no_password": func(t *testing.T, c *cluster, srvURL string, _ *mailer.Recorder) (string, int64) {
			tok, id := anonymousLoginWithID(t, srvURL, "owned")
			_, err := c.bootstrapPool.Exec(context.Background(),
				`WITH a AS (INSERT INTO player_accounts (email, email_verified_at)
				            VALUES ('first@example.test', now()) RETURNING id)
				 UPDATE project_players SET player_account_id = a.id, email = 'first@example.test',
				        email_verified_at = now() FROM a WHERE project_players.id = $1`, id)
			require.NoError(t, err)
			return tok, id
		},
	}
	for name, start := range cases {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "owned")
			srv, rec := newFullStackServer(t, c)
			token, id := start(t, c, srv.URL, rec)
			passwordHash := func() (h []byte) {
				require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
					`SELECT password_hash FROM project_players WHERE id = $1`, id).Scan(&h))
				return h
			}
			before, mails := passwordHash(), len(rec.Sent)

			resp, body := linkEmail(t, srv.URL, "owned", token, "thief@example.test", "thief-password-3")

			assert.Equal(t, []any{http.StatusConflict, before, mails, []int64{id}},
				[]any{resp.StatusCode, passwordHash(), len(rec.Sent), emailHolders(t, c, "first@example.test")}, string(body))
		})
	}
}

// A reset never creates a player: for an address that nobody proved, it sends
// nothing. Checked for a disabled player, an unlinked player, and while
// signup is off.
func TestPasswordReset_should_not_create_a_player_past_a_lifecycle_control(t *testing.T) {
	cases := []struct {
		name      string
		signupOff bool
		block     string
	}{
		{"for_a_disabled_player", false, `UPDATE project_players SET disabled_at = now() WHERE id = $1`},
		{"for_an_unlinked_player", false, `UPDATE project_players SET unlinked_at = now() WHERE id = $1`},
		{"while_signup_is_off", true, `SELECT $1::bigint`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lifecycle")
			srv, rec := newFullStackServer(t, c)
			if tc.signupOff {
				srv, rec = newFullStackServerWith(t, c, func(d *httpapi.Deps) { d.PlayerSignupDisabled = true })
			}
			email := "own@example.test"
			tok, id := anonymousLoginWithID(t, srv.URL, "lifecycle")
			resp, body := linkEmail(t, srv.URL, "lifecycle", tok, email, "first-password-1")
			require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
			_, err := c.bootstrapPool.Exec(context.Background(), tc.block, id)
			require.NoError(t, err)
			mails := len(rec.Sent)

			resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "lifecycle",
				map[string]string{"email": email})

			var players int
			require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
				`SELECT count(*) FROM project_players`).Scan(&players))
			assert.Equal(t, []int{http.StatusAccepted, 0, 1}, []int{resp.StatusCode, len(rec.Sent) - mails, players}, string(body))
		})
	}
}

// Spaces around an address are the same inbox: one challenge and one mail.
func TestAuthSignup_should_treat_a_padded_address_as_the_same_address(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "padded")
	srv, rec := newFullStackServer(t, c)
	for _, email := range []string{"victim@example.test", " victim@example.test ", "victim@EXAMPLE.test"} {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "padded",
			map[string]string{"email": email, "password": "some-password-1"})
		require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	}

	var rows int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM email_challenges WHERE btrim(email::text) ILIKE 'victim@example.test'`).Scan(&rows))
	assert.Equal(t, []int{1, 1}, []int{rows, len(rec.Sent)})
}

// The "account already exists" notice for a verified account is throttled per
// recipient, so duplicate signups cannot flood its owner.
func TestSignup_duplicate_notice_for_verified_account_is_throttled(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "notice")
	srv, rec := newFullStackServer(t, c)
	email := "owner@example.test"
	signupVerifiedPlayer(t, srv.URL, "notice", rec, email, "owner-password-1")
	before := len(rec.Sent)

	for i := 0; i < 2; i++ {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "notice",
			map[string]string{"email": email, "password": "someone-else-1"})
		require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	}

	assert.Equal(t, 1, len(rec.Sent)-before, "duplicate-signup notice must be throttled to one per cooldown")
}

// The cooldown is per mailbox, not per spelling. The database matches the
// address without case, so a new spelling must not get a new cooldown.
func TestSignup_duplicate_notice_cooldown_should_ignore_email_case(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "notice-case")
	srv, rec := newFullStackServer(t, c)
	signupVerifiedPlayer(t, srv.URL, "notice-case", rec, "owner@example.test", "owner-password-1")
	before := len(rec.Sent)

	for _, email := range []string{"owner@example.test", "Owner@example.test", "OWNER@EXAMPLE.TEST"} {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "notice-case",
			map[string]string{"email": email, "password": "someone-else-1"})
		require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	}

	assert.Equal(t, 1, len(rec.Sent)-before, "a new spelling of the address got a new cooldown")
}

// customTokenLogin signs a player in with a tenant-signed token and returns
// its access token and player id.
func customTokenLogin(t *testing.T, baseURL, apiKey string, priv ed25519.PrivateKey, externalID string) (string, int64) {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, baseURL+"/v1/auth/custom-token", apiKey,
		map[string]string{"token": signCustomToken(t, priv, externalID)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out struct {
		AccessToken string `json:"access_token"`
		PlayerID    int64  `json:"player_id"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	return out.AccessToken, out.PlayerID
}

// A custom-token external id is chosen by the developer and can start with
// "user_", like the ids that signup makes. When such a player asked for the
// victim's address with a link, the victim's verify must not give that
// player's sign-in the victim's verified account.
func TestAuthSignup_should_not_take_over_a_pending_row_linked_by_a_custom_token_player(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "ctsquat")
	priv := seedCustomTokenKey(t, c, tenantID)
	srv, rec := newFullStackServer(t, c)
	email := "victim@example.test"
	tok, attackerID := customTokenLogin(t, srv.URL, "ctsquat", priv, "studio-1001")
	resp, body := linkEmail(t, srv.URL, "ctsquat", tok, email, "attacker-password-1")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "ctsquat",
		map[string]string{"email": email, "password": "victim-password-2"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "ctsquat",
		map[string]string{"email": email, "code": latestVerifyCode(t, rec), "password": "victim-password-2"})

	var attackerRowVerified bool
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT email_verified_at IS NOT NULL FROM project_players WHERE id = $1`, attackerID).Scan(&attackerRowVerified))
	assert.False(t, attackerRowVerified, "the custom-token player now owns a verified account for the victim's email")
}

// An address that a player with a lasting sign-in (custom token, Steam) asked
// for with a link must not become that player's account when the victim
// resets the password and then verifies.
func TestAuthVerify_should_not_promote_a_linked_pending_row_after_a_password_reset(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "resetsquat")
	priv := seedCustomTokenKey(t, c, tenantID)
	srv, rec := newFullStackServer(t, c)
	email, victimPW := "victim@example.test", "victim-password-2"
	tok, attackerID := customTokenLogin(t, srv.URL, "resetsquat", priv, "dev-keyed-77")
	resp, body := linkEmail(t, srv.URL, "resetsquat", tok, email, "attacker-password-1")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	// The link mailed this code to the victim's inbox.
	verifyCode := latestVerifyCode(t, rec)
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "resetsquat",
		map[string]string{"email": email, "password": victimPW})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	mails := len(rec.Sent)
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "resetsquat",
		map[string]string{"email": email})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	require.Equal(t, mails, len(rec.Sent), "a reset for an address that nobody proved must mail nothing")

	doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "resetsquat",
		map[string]string{"email": email, "code": verifyCode, "password": victimPW})

	var attackerRowVerified bool
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT email_verified_at IS NOT NULL FROM project_players WHERE id = $1`, attackerID).Scan(&attackerRowVerified))
	assert.False(t, attackerRowVerified, "the custom-token player now owns a verified account for the victim's email")
}
