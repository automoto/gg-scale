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
	"github.com/automoto/gg-scale/internal/verifycode"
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
			map[string]string{"email": "cap@example.com", "code": wrongCode(code), "new_password": "newpassword"})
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

// An invite accept with no player for the address makes a player with no
// password. Game sign-in needs a password, so the reset in the game is the
// only way in for that player.
func TestPasswordReset_should_give_a_first_password_to_a_player_that_an_invite_made(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "key-a")
	adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")
	invitePlayerAndAccept(t, srv.URL, rec, cookie, csrf, tenantID, projectID, "invited@example.com", "websitepass1")
	var invitedID int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT id FROM project_players WHERE email = 'invited@example.com'`).Scan(&invitedID))
	mailsBefore := len(rec.Sent)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "key-a",
		map[string]string{"email": "invited@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	require.Len(t, rec.Sent, mailsBefore+1, "the invited player must get a reset code")
	code := extractVerifyToken(t, rec.Sent[mailsBefore].Body)
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "key-a",
		map[string]string{"email": "invited@example.com", "code": code, "new_password": "gamepassword1"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
	sess := loginPlayer(t, srv.URL, "key-a", "invited@example.com", "gamepassword1")

	assert.Equal(t, invitedID, sess.PlayerID)
}

// seedPlayerWithAddress makes a player with a proven address and no
// password. An empty kind leaves identity_kind NULL, as on a row from before
// the column.
func seedPlayerWithAddress(t *testing.T, c *cluster, tenantID, projectID int64, externalID, kind, email string) int64 {
	t.Helper()
	var kindArg any
	if kind != "" {
		kindArg = kind
	}
	var id int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`INSERT INTO project_players (tenant_id, project_id, external_id, identity_kind, email, email_verified_at)
		 VALUES ($1, $2, $3, $4, $5, now()) RETURNING id`,
		tenantID, projectID, externalID, kindArg, email).Scan(&id))
	return id
}

// refusedResetPlayers have no password, and another credential opens them: a
// Steam or custom-token player, or an anonymous player that a link invite gave
// an address (a reset would end the sessions of the device that plays it).
// Neither step of the reset gives them a password.
var refusedResetPlayers = []struct {
	name       string
	externalID string
	kind       string
	customSeen bool
}{
	{"steam player", "steam:76561198000000001", "steam", false},
	{"custom-token player", "studio-player-7", "custom", false},
	{"custom-token player with an id like an invite", "user_0123456789abcdef0123456789abcdef", "custom", false},
	{"anonymous player with a linked address", "anon_0123456789abcdef0123456789abcdef", "generated", false},
	{"custom-token player from before the kind column", "user_fedcba9876543210fedcba9876543210", "", true},
}

// seedRefusedResetPlayer makes player i of refusedResetPlayers. A row from
// before the kind column gets the custom-token event that its kind is read
// from.
func seedRefusedResetPlayer(t *testing.T, c *cluster, tenantID, projectID int64, i int, email string) int64 {
	t.Helper()
	tc := refusedResetPlayers[i]
	id := seedPlayerWithAddress(t, c, tenantID, projectID, tc.externalID, tc.kind, email)
	if !tc.customSeen {
		return id
	}
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO audit_log (tenant_id, actor_user_id, action, occurred_at)
		 SELECT tenant_id, id, 'auth.custom_token', created_at FROM project_players WHERE id = $1`, id)
	require.NoError(t, err)
	return id
}

// seedResetCode stores a live reset code on the player, as a request does,
// and returns the code. The test servers have no signing key.
func seedResetCode(t *testing.T, c *cluster, playerID int64) string {
	t.Helper()
	code := generatedCode(t)
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET password_reset_code_hash = $1, password_reset_salt = $2,
		 password_reset_expires_at = now() + interval '15 minutes' WHERE id = $3`,
		verifycode.HashCode(nil, challengeSalt, code), challengeSalt, playerID)
	require.NoError(t, err)
	return code
}

// A mailed code must not give a password to a player that another
// credential opens.
func TestPasswordReset_should_mail_no_code_to_a_player_with_no_password_that_an_invite_did_not_make(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)
	for i, tc := range refusedResetPlayers {
		t.Run(tc.name, func(t *testing.T) {
			email := fmt.Sprintf("player%d@example.com", i)
			seedRefusedResetPlayer(t, c, tenantID, projectID, i, email)
			mailsBefore := len(rec.Sent)

			resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
				map[string]string{"email": email})
			require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

			assert.Len(t, rec.Sent, mailsBefore)
		})
	}
}

// An invite made this player before the kind column, and the backfill has not
// reached the row yet. Its history reads as generated, so it gets the code.
func TestPasswordReset_should_give_a_first_password_to_an_invited_player_from_before_the_kind_column(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)
	seedPlayerWithAddress(t, c, tenantID, projectID, "user_00112233445566778899aabbccddeeff", "", "old-invited@example.com")

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "pw",
		map[string]string{"email": "old-invited@example.com"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))

	assert.Len(t, rec.Sent, 1)
}

// The confirm checks the rule of the request too: a code that is stored on a
// player that another credential opens sets no password and keeps its session
// epoch.
func TestPasswordResetConfirm_should_refuse_a_player_with_no_password_that_an_invite_did_not_make(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, _ := newFullStackServer(t, c)
	for i, tc := range refusedResetPlayers {
		t.Run(tc.name, func(t *testing.T) {
			email := fmt.Sprintf("player%d@example.com", i)
			id := seedRefusedResetPlayer(t, c, tenantID, projectID, i, email)
			code := seedResetCode(t, c, id)
			var epochBefore int64
			require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
				`SELECT session_epoch FROM project_players WHERE id = $1`, id).Scan(&epochBefore))

			resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
				map[string]string{"email": email, "code": code, "new_password": "gamepassword1"})
			require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))

			var unchanged bool
			require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
				`SELECT password_hash IS NULL AND session_epoch = $2 FROM project_players WHERE id = $1`,
				id, epochBefore).Scan(&unchanged))
			assert.True(t, unchanged, "the confirm must set no password and keep the session epoch")
		})
	}
}

// An invite made this player before the kind column. Its history reads as
// generated, so the confirm gives it its first password.
func TestPasswordResetConfirm_should_give_a_first_password_to_an_invited_player_from_before_the_kind_column(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, _ := newFullStackServer(t, c)
	id := seedPlayerWithAddress(t, c, tenantID, projectID, "user_00112233445566778899aabbccddeeff", "", "old-invited@example.com")
	code := seedResetCode(t, c, id)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "pw",
		map[string]string{"email": "old-invited@example.com", "code": code, "new_password": "gamepassword1"})

	assert.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
}

// ── profile email change (verification-mail throttle) ───────────────────────

// One signed-in player gets one code mail in a minute, for any address. Without
// this limit a session could mail codes to many addresses.
func TestPlayerEmailMint_should_mail_one_code_per_player_per_minute(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)
	withPassword := signupVerifiedPlayer(t, srv.URL, "pw", rec, "changer@example.com", "password1")
	anonymous, _ := anonymousLoginWithID(t, srv.URL, "pw")
	before := len(rec.Sent)

	for _, victim := range []string{"v1@example.com", "v2@example.com", "v3@example.com"} {
		authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "pw", withPassword.AccessToken,
			map[string]string{"email": victim})
	}
	afterProfile := len(rec.Sent) - before
	for _, victim := range []string{"v4@example.com", "v5@example.com", "v6@example.com"} {
		linkEmail(t, srv.URL, "pw", anonymous, victim, "password2")
	}

	assert.Equal(t, []int{1, 1}, []int{afterProfile, len(rec.Sent) - before - afterProfile})
}

// The mail throttle of an email change is also for the address: one address
// gets one code while that code is live.
func TestProfileEmailChange_should_mail_one_code_to_an_address_while_the_code_is_live(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pw")
	srv, rec := newFullStackServer(t, c)

	sess := signupVerifiedPlayer(t, srv.URL, "pw", rec, "changer@example.com", "password1")
	before := len(rec.Sent)

	var got []int
	for range 3 {
		resp, _ := authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "pw", sess.AccessToken,
			map[string]string{"email": "victim@example.com"})
		got = append(got, resp.StatusCode)
	}

	assert.Equal(t, []int{http.StatusAccepted, http.StatusNoContent, http.StatusNoContent}, got)
	assert.Equal(t, before+1, len(rec.Sent))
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
		`UPDATE email_challenges SET last_sent_at = now() - interval '2 minutes'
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

	// Every session of the player ends, as after a password reset: the
	// refresh token and the access token of the caller too.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/refresh", "pw",
		map[string]string{"refresh_token": sess.RefreshToken})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp, _ = authedReq(t, http.MethodGet, srv.URL+"/v1/profile", "pw", sess.AccessToken, nil)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"after change-password, an access token from before it still works")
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
