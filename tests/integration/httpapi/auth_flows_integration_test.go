//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
)

// ── helpers ─────────────────────────────────────────────────────────────────

type authSession struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	PlayerID     int64  `json:"player_id"`
}

// signupVerifiedPlayer runs signup → verify and returns a logged-in session.
func signupVerifiedPlayer(t *testing.T, srvURL, apiKey string, rec *mailer.Recorder, email, password string) authSession {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, srvURL+"/v1/auth/signup", apiKey,
		map[string]string{"email": email, "password": password})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)
	resp, body = doJSON(t, http.MethodPost, srvURL+"/v1/auth/verify", apiKey,
		map[string]string{"email": email, "code": code, "password": password})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	return loginPlayer(t, srvURL, apiKey, email, password)
}

func loginPlayer(t *testing.T, srvURL, apiKey, email, password string) authSession {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, srvURL+"/v1/auth/login", apiKey,
		map[string]string{"email": email, "password": password})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var s authSession
	require.NoError(t, json.Unmarshal(body, &s))
	return s
}

func loginStatus(t *testing.T, srvURL, apiKey, email, password string) int {
	t.Helper()
	resp, _ := doJSON(t, http.MethodPost, srvURL+"/v1/auth/login", apiKey,
		map[string]string{"email": email, "password": password})
	return resp.StatusCode
}

// ── password reset (request + confirm) ──────────────────────────────────────

func TestPasswordReset_full_in_client_flow(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "reset@example.com", "oldpassword")

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
		map[string]string{"email": "reset@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)

	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
		map[string]string{"email": "reset@example.com", "code": code, "new_password": "newpassword"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))

	assert.Equal(t, http.StatusUnauthorized, loginStatus(t, srv.URL, "pw", "reset@example.com", "oldpassword"))
	fresh := loginPlayer(t, srv.URL, "pw", "reset@example.com", "newpassword")
	assert.Equal(t, sess.PlayerID, fresh.PlayerID)

	// Every pre-reset credential is dead: refresh token and live access token.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/refresh", "pw",
		map[string]string{"refresh_token": sess.RefreshToken})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "old refresh token must be revoked")
	resp, _ = authedReq(t, http.MethodGet, srv.URL+"/v1/profile", "pw", sess.AccessToken, nil)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "old access token must die at the epoch gate")
}

func TestPasswordReset_unknown_email_is_opaque(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
		map[string]string{"email": "nobody@example.com"})
	assert.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	assert.Empty(t, rec.Sent, "an unknown email must not produce mail")
}

func TestPasswordReset_wrong_codes_hit_attempt_cap(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	signupVerifiedPlayer(t, srv.URL, "pw", rec, "cap@example.com", "oldpassword")
	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
		map[string]string{"email": "cap@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)

	for range 5 {
		resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
			map[string]string{"email": "cap@example.com", "code": "000000", "new_password": "newpassword"})
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	}
	// The cap blocks even the correct code now.
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
		map[string]string{"email": "cap@example.com", "code": code, "new_password": "newpassword"})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(body))
}

func TestPasswordReset_bad_new_password_does_not_burn_the_code(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	signupVerifiedPlayer(t, srv.URL, "pw", rec, "burn@example.com", "oldpassword")
	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
		map[string]string{"email": "burn@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
		map[string]string{"email": "burn@example.com", "code": code, "new_password": "short"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))

	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
		map[string]string{"email": "burn@example.com", "code": code, "new_password": "newpassword"})
	assert.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
}

func TestPasswordReset_success_clears_lifetime_state(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "budget@example.com", "oldpassword")

	// Earlier recovery activity left lifetime state behind.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET password_reset_lifetime_attempts = 5 WHERE id = $1`, sess.PlayerID)
	require.NoError(t, err)

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
		map[string]string{"email": "budget@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
		map[string]string{"email": "budget@example.com", "code": code, "new_password": "newpassword"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))

	var lifetime int
	var locked *time.Time
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT password_reset_lifetime_attempts, password_reset_locked_until
		 FROM project_players WHERE id = $1`, sess.PlayerID).Scan(&lifetime, &locked))
	assert.Zero(t, lifetime, "a successful reset must restart the lifetime budget")
	assert.Nil(t, locked)
}

func TestPasswordReset_recovery_possible_after_lockout_expires(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "unlock@example.com", "oldpassword")

	// The lifetime cap tripped yesterday; the 24h lock has expired.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players
		 SET password_reset_lifetime_attempts = 20,
		     password_reset_locked_until = now() - interval '1 hour'
		 WHERE id = $1`, sess.PlayerID)
	require.NoError(t, err)

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
		map[string]string{"email": "unlock@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)

	// The correct code must work — an expired lock must not re-arm itself
	// before the compare.
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
		map[string]string{"email": "unlock@example.com", "code": code, "new_password": "newpassword"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
	assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "pw", "unlock@example.com", "newpassword"))
}

func TestPasswordReset_request_cooldown_sends_one_mail(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	signupVerifiedPlayer(t, srv.URL, "pw", rec, "cool@example.com", "oldpassword")
	mailsBefore := len(rec.Sent)
	for range 2 {
		resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
			map[string]string{"email": "cool@example.com"})
		require.Equal(t, http.StatusAccepted, resp.StatusCode)
	}
	assert.Equal(t, mailsBefore+1, len(rec.Sent),
		"a second request inside the cooldown must stay opaque and send nothing")
}

// ── profile email change (verification-mail throttle) ───────────────────────

func TestProfileEmailChange_cooldown_bounds_verification_mail(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "changer@example.com", "password1")

	// Clear the signup-era send timestamp so the first change is eligible.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET email_verification_last_sent_at = now() - interval '2 minutes' WHERE id = $1`,
		sess.PlayerID)
	require.NoError(t, err)
	before := len(rec.Sent)

	// Changing to a new address sends exactly one verification mail.
	resp, body := authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "pw", sess.AccessToken,
		map[string]string{"email": "victim@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	// Rapid repeats to attacker-chosen addresses are throttled: the
	// per-recipient cooldown sends nothing more within the window, so a player
	// can't turn PATCH /v1/profile into a verification-mail cannon.
	for _, target := range []string{"victim@example.com", "victim2@example.com", "victim3@example.com"} {
		resp, _ = authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "pw", sess.AccessToken,
			map[string]string{"email": target})
		assert.Contains(t, []int{http.StatusAccepted, http.StatusNoContent}, resp.StatusCode)
	}
	assert.Equal(t, before+1, len(rec.Sent), "cooldown bounds profile-email verification to one send per window")
}

func TestProfileEmailChange_unchanged_verified_sends_nothing(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "steady@example.com", "password1")
	before := len(rec.Sent)

	// Re-submitting the already-verified address is a pure no-op: no mail.
	resp, body := authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "pw", sess.AccessToken,
		map[string]string{"email": "steady@example.com"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
	assert.Equal(t, before, len(rec.Sent))
}

// ── resend verification ─────────────────────────────────────────────────────

func TestVerifyResend_fresh_code_replaces_the_old_one(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "pw",
		map[string]string{"email": "resend@example.com", "password": "supersecret"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	oldCode := extractVerifyToken(t, rec.Sent[0].Body)

	// Cooldown holds first; backdate the send to get past it.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify/resend", "pw",
		map[string]string{"email": "resend@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Len(t, rec.Sent, 1, "resend inside the cooldown must not mail")

	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET email_verification_last_sent_at = now() - interval '2 minutes'
		 WHERE email = 'resend@example.com'`)
	require.NoError(t, err)
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify/resend", "pw",
		map[string]string{"email": "resend@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Len(t, rec.Sent, 2)
	newCode := extractVerifyToken(t, rec.Sent[1].Body)

	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "pw",
		map[string]string{"email": "resend@example.com", "code": oldCode, "password": "supersecret"})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "the old code must be replaced")
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "pw",
		map[string]string{"email": "resend@example.com", "code": newCode, "password": "supersecret"})
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
}

func TestVerifyResend_opaque_for_unknown_and_verified(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	signupVerifiedPlayer(t, srv.URL, "pw", rec, "done@example.com", "supersecret")
	mailsBefore := len(rec.Sent)

	for _, email := range []string{"nobody@example.com", "done@example.com"} {
		resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify/resend", "pw",
			map[string]string{"email": email})
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	}
	assert.Equal(t, mailsBefore, len(rec.Sent))
}

// ── change password ─────────────────────────────────────────────────────────

func TestChangePassword_full_flow(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "change@example.com", "oldpassword")

	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/password", "pw", sess.AccessToken,
		map[string]string{"current_password": "wrongwrong", "new_password": "newpassword"})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))

	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/password", "pw", sess.AccessToken,
		map[string]string{"current_password": "oldpassword", "new_password": "newpassword"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))

	assert.Equal(t, http.StatusUnauthorized, loginStatus(t, srv.URL, "pw", "change@example.com", "oldpassword"))
	assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "pw", "change@example.com", "newpassword"))

	// Refresh tokens are revoked; the current access token survives its TTL.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/refresh", "pw",
		map[string]string{"refresh_token": sess.RefreshToken})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp, _ = authedReq(t, http.MethodGet, srv.URL+"/v1/profile", "pw", sess.AccessToken, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode,
		"change-password must not kill the caller's live access token")
}

// A reset that commits between the compare and the write of change-password
// (the row lock holds the write back until then) must keep its password.
func TestChangePassword_should_not_overwrite_a_password_that_a_reset_set(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)
	email := "overwrite@example.com"
	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, email, "oldpassword")
	resetHash, err := bcrypt.GenerateFromPassword([]byte("resetpassword"), bcrypt.MinCost)
	require.NoError(t, err)

	status := raceAgainstCommit(t, c, "project_players",
		fmt.Sprintf(`UPDATE project_players SET password_hash = decode('%x', 'hex'), session_epoch = session_epoch + 1
			WHERE id = %d`, resetHash, sess.PlayerID),
		func() int {
			resp, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/password", "pw", sess.AccessToken,
				map[string]string{"current_password": "oldpassword", "new_password": "stalepassword"})
			return resp.StatusCode
		})

	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "pw", email, "resetpassword"))
	assert.Equal(t, http.StatusUnauthorized, loginStatus(t, srv.URL, "pw", email, "stalepassword"))
}

func TestChangePassword_anonymous_player_has_no_credentials(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, _ := newFullStackServer(t, c)

	tok, _ := anonymousLoginWithID(t, srv.URL, "pw")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/password", "pw", tok,
		map[string]string{"current_password": "whatever1", "new_password": "newpassword"})
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "link")
}

// ── self-service disable ────────────────────────────────────────────────────

func TestDisable_anonymous_player_immediate(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, _ := newFullStackServer(t, c)

	tok, id := anonymousLoginWithID(t, srv.URL, "pw")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/disable", "pw", tok,
		map[string]string{})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))

	resp, _ = authedReq(t, http.MethodGet, srv.URL+"/v1/profile", "pw", tok, nil)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"disable must kill live access tokens at the epoch gate")

	var disabled bool
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT disabled_at IS NOT NULL FROM project_players WHERE id = $1`, id).Scan(&disabled))
	assert.True(t, disabled)
}

func TestDisable_credentialed_requires_password_and_admin_reenable_restores(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "gone@example.com", "supersecret")

	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/disable", "pw", sess.AccessToken,
		map[string]string{})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/disable", "pw", sess.AccessToken,
		map[string]string{"password": "wrongwrong"})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))

	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/disable", "pw", sess.AccessToken,
		map[string]string{"password": "supersecret"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
	assert.Equal(t, http.StatusUnauthorized, loginStatus(t, srv.URL, "pw", "gone@example.com", "supersecret"))

	// Admin re-enable (control panel path) restores the account with data intact.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET disabled_at = NULL WHERE id = $1`, sess.PlayerID)
	require.NoError(t, err)
	restored := loginPlayer(t, srv.URL, "pw", "gone@example.com", "supersecret")
	assert.Equal(t, sess.PlayerID, restored.PlayerID)
}

// authAuditTarget returns the target of the one audit row for the player and
// action. It fails the test when there is not exactly one such row.
func authAuditTarget(t *testing.T, c *cluster, action string, playerID int64) string {
	t.Helper()
	var target string
	var rows int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT coalesce(max(target), ''), count(*) FROM audit_log WHERE action = $1 AND actor_user_id = $2`,
		action, playerID).Scan(&target, &rows))
	require.Equal(t, int64(1), rows, "audit rows for %s", action)
	return target
}

// The auth audit rows name the player by id, so the audit log holds no
// player address.
func TestAuthAudit_should_name_the_player_by_id_not_by_email(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)
	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "audited@example.com", "supersecret")

	targets := []string{authAuditTarget(t, c, "auth.signup", sess.PlayerID), authAuditTarget(t, c, "auth.login", sess.PlayerID)}

	id := strconv.FormatInt(sess.PlayerID, 10)
	assert.Equal(t, []string{id, id}, targets)
}

// The external id of a custom token is chosen by the developer and can be
// an address, so the audit row names the player by id and holds no
// external id in any column.
func TestAuthAudit_custom_token_should_name_the_player_by_id_not_by_external_id(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "ct")
	priv := seedCustomTokenKey(t, c, tenantID)
	srv, _ := newFullStackServer(t, c)
	const sub = "custom.sub@example.com"
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "ct",
		map[string]string{"token": signCustomToken(t, priv, sub)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var sess authSession
	require.NoError(t, json.Unmarshal(body, &sess))

	target := authAuditTarget(t, c, "auth.custom_token", sess.PlayerID)
	var holding int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log a WHERE strpos(a::text, $1) > 0`, sub).Scan(&holding))

	assert.Equal(t, []any{strconv.FormatInt(sess.PlayerID, 10), int64(0)}, []any{target, holding})
}

// Verify needs the password of the player. A player with no password could
// never verify a new profile email, and the change would drop a verified one.
// The change is refused and nothing is written.
func TestProfile_should_refuse_an_email_change_for_a_player_with_no_password(t *testing.T) {
	cases := map[string]string{
		"an_anonymous_player": `SELECT $1::bigint`,
		"an_invited_player_with_a_verified_email": `WITH a AS (INSERT INTO player_accounts (email, email_verified_at)
			VALUES ('invited@example.test', now()) RETURNING id)
			UPDATE project_players SET player_account_id = a.id, email = 'invited@example.test',
			       email_verified_at = now() FROM a WHERE project_players.id = $1`,
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "nopw")
			srv, rec := newFullStackServer(t, c)
			tok, id := anonymousLoginWithID(t, srv.URL, "nopw")
			_, err := c.bootstrapPool.Exec(context.Background(), setup, id)
			require.NoError(t, err)
			state := func() (email *string, verified bool) {
				require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
					`SELECT email::text, email_verified_at IS NOT NULL FROM project_players WHERE id = $1`, id).Scan(&email, &verified))
				return email, verified
			}
			emailBefore, verifiedBefore := state()

			resp, body := authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "nopw", tok,
				map[string]string{"email": "new@example.test"})

			emailAfter, verifiedAfter := state()
			assert.Equal(t, []any{http.StatusConflict, emailBefore, verifiedBefore, 0},
				[]any{resp.StatusCode, emailAfter, verifiedAfter, len(rec.Sent)}, string(body))
		})
	}
}

// ── session races ───────────────────────────────────────────────────────────

// tenantTx opens a transaction as the app role with the tenant set, to run the
// statements of one handler by hand.
func tenantTx(t *testing.T, c *cluster, tenantID int64) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := c.appPool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", strconv.FormatInt(tenantID, 10))
	require.NoError(t, err)
	return tx
}

func sessionParams(projectID, playerID int64, refreshToken string) sqlcgen.CreateSessionParams {
	sum := sha256.Sum256([]byte(refreshToken))
	return sqlcgen.CreateSessionParams{
		ProjectID: projectID, PlayerID: playerID, RefreshHash: sum[:],
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
	}
}

func refreshStatus(t *testing.T, srvURL, apiKey, refreshToken string) int {
	t.Helper()
	resp, _ := doJSON(t, http.MethodPost, srvURL+"/v1/auth/refresh", apiKey,
		map[string]string{"refresh_token": refreshToken})
	return resp.StatusCode
}

// The statements of a login, with a reset confirm that commits where the login
// compares the password.
func TestLogin_should_not_leave_a_session_that_refreshes_after_a_password_reset(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "race")
	srv, rec := newFullStackServer(t, c)
	email := "login-race@example.com"
	signupVerifiedPlayer(t, srv.URL, "race", rec, email, "oldpassword")
	ctx := context.Background()

	login := tenantTx(t, c, tenantID)
	lq := sqlcgen.New(login)
	row, err := lq.GetPlayerByEmail(ctx, sqlcgen.GetPlayerByEmailParams{ProjectID: projectID, Email: &email})
	require.NoError(t, err)

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "race", map[string]string{"email": email})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "race",
		map[string]string{"email": email, "code": code, "new_password": "newpassword"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))

	params := sessionParams(projectID, row.ID, "login-in-flight")
	params.SessionGeneration = row.SessionGeneration
	_, err = lq.CreateSession(ctx, params)
	require.NoError(t, err)
	require.NoError(t, login.Commit(ctx))

	assert.Equal(t, http.StatusUnauthorized, refreshStatus(t, srv.URL, "race", "login-in-flight"))
}

// The statements of a refresh, not committed, while change-password revokes
// "every" session: the revoke does not see the rotated row.
func TestRefresh_should_not_leave_a_session_that_refreshes_after_a_password_change(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "race")
	srv, rec := newFullStackServer(t, c)
	sess := signupVerifiedPlayer(t, srv.URL, "race", rec, "refresh-race@example.com", "oldpassword")
	ctx := context.Background()

	refresh := tenantTx(t, c, tenantID)
	rq := sqlcgen.New(refresh)
	oldHash := sha256.Sum256([]byte(sess.RefreshToken))
	row, err := rq.GetSessionByRefreshHash(ctx, sqlcgen.GetSessionByRefreshHashParams{ProjectID: projectID, RefreshHash: oldHash[:]})
	require.NoError(t, err)
	n, err := rq.RevokeSession(ctx, row.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	params := sessionParams(projectID, row.PlayerID, "rotated-in-flight")
	params.SessionGeneration = row.SessionGeneration
	_, err = rq.CreateSession(ctx, params)
	require.NoError(t, err)

	changed := make(chan int, 1)
	go func() {
		resp, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/password", "race", sess.AccessToken,
			map[string]string{"current_password": "oldpassword", "new_password": "newpassword"})
		changed <- resp.StatusCode
	}()
	require.Eventually(t, func() bool {
		var waiting int
		err := c.bootstrapPool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%UPDATE sessions%'`).Scan(&waiting)
		return err == nil && waiting > 0
	}, 30*time.Second, 20*time.Millisecond, "revoke-all never waited for the refresh")
	require.NoError(t, refresh.Commit(ctx))
	require.Equal(t, http.StatusNoContent, <-changed)

	assert.Equal(t, http.StatusUnauthorized, refreshStatus(t, srv.URL, "race", "rotated-in-flight"))
}

// Each sign-in stores the generation that it read, so its session still
// refreshes for a player whose generation is above 0.
func TestSignIn_should_give_a_session_that_refreshes_when_the_generation_has_moved(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "race")
	priv := seedCustomTokenKey(t, c, tenantID)
	srv, rec := newFullStackServer(t, c)
	customToken := func() authSession {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "race",
			map[string]string{"token": signCustomToken(t, priv, "epoch-sub")})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var s authSession
		require.NoError(t, json.Unmarshal(body, &s))
		return s
	}
	signupVerifiedPlayer(t, srv.URL, "race", rec, "epoch@example.com", "password1")
	customToken()
	_, err := c.bootstrapPool.Exec(context.Background(), `UPDATE project_players SET session_generation = 3`)
	require.NoError(t, err)

	login := loginPlayer(t, srv.URL, "race", "epoch@example.com", "password1")
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/refresh", "race",
		map[string]string{"refresh_token": login.RefreshToken})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var rotated authSession
	require.NoError(t, json.Unmarshal(body, &rotated))

	assert.Equal(t, http.StatusOK, refreshStatus(t, srv.URL, "race", rotated.RefreshToken), "refresh of a refreshed session")
	assert.Equal(t, http.StatusOK, refreshStatus(t, srv.URL, "race", customToken().RefreshToken), "custom-token session")
}

// The release before migration 0065 inserts sessions with no generation. They
// must refresh while both releases run.
func TestRefresh_should_accept_a_session_that_stores_no_generation(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "race")
	srv, _ := newFullStackServer(t, c)
	_, id := anonymousLoginWithID(t, srv.URL, "race")
	sum := sha256.Sum256([]byte("previous-release-token"))
	_, err := c.bootstrapPool.Exec(context.Background(),
		`WITH p AS (UPDATE project_players SET session_generation = 3 WHERE id = $3)
		 INSERT INTO sessions (tenant_id, project_id, player_id, refresh_hash, expires_at)
		 VALUES ($1, $2, $3, $4, now() + interval '1 hour')`, tenantID, projectID, id, sum[:])
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, refreshStatus(t, srv.URL, "race", "previous-release-token"))
}

// Reset confirm holds the player row and then revokes the sessions; a refresh
// holds its session and then inserts one, which needs the foreign-key lock on
// the player row.
func TestPasswordResetConfirm_should_not_deadlock_with_a_refresh(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "race")
	srv, rec := newFullStackServer(t, c)
	email := "deadlock@example.com"
	sess := signupVerifiedPlayer(t, srv.URL, "race", rec, email, "oldpassword")
	ctx := context.Background()

	reset := tenantTx(t, c, tenantID)
	sq := sqlcgen.New(reset)
	_, err := sq.GetPlayerPasswordResetState(ctx, sqlcgen.GetPlayerPasswordResetStateParams{ProjectID: projectID, Email: &email})
	require.NoError(t, err)
	refresh := tenantTx(t, c, tenantID)
	rq := sqlcgen.New(refresh)
	oldHash := sha256.Sum256([]byte(sess.RefreshToken))
	row, err := rq.GetSessionByRefreshHash(ctx, sqlcgen.GetSessionByRefreshHashParams{ProjectID: projectID, RefreshHash: oldHash[:]})
	require.NoError(t, err)
	_, err = rq.RevokeSession(ctx, row.ID)
	require.NoError(t, err)

	// With FOR UPDATE on the player row, each side needs what the other holds.
	errs := make(chan error, 2)
	go func() {
		_, e := rq.CreateSession(ctx, sessionParams(projectID, sess.PlayerID, "rotated"))
		if e == nil {
			e = refresh.Commit(ctx)
		}
		errs <- e
	}()
	go func() {
		_, e := sq.RevokeActivePlayerSessions(ctx, sqlcgen.RevokeActivePlayerSessionsParams{ProjectID: projectID, PlayerID: sess.PlayerID})
		errs <- e
	}()

	assert.NoError(t, <-errs)
	assert.NoError(t, <-errs)
}

func TestVerify_row_lock_should_not_block_a_session_insert(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "race")
	srv, rec := newFullStackServer(t, c)
	email := "verify-lock@example.com"
	sess := signupVerifiedPlayer(t, srv.URL, "race", rec, email, "oldpassword")
	ctx := context.Background()

	verify := tenantTx(t, c, tenantID)
	_, err := sqlcgen.New(verify).GetPlayerVerificationState(ctx, sqlcgen.GetPlayerVerificationStateParams{ProjectID: projectID, Email: &email})
	require.NoError(t, err)
	insert := tenantTx(t, c, tenantID)
	_, err = insert.Exec(ctx, "SET LOCAL lock_timeout = '2s'")
	require.NoError(t, err)

	_, err = sqlcgen.New(insert).CreateSession(ctx, sessionParams(projectID, sess.PlayerID, "other-device"))

	assert.NoError(t, err)
}
