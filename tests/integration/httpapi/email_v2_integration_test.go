//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/steamauth"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// Player email model v2: a player row has an email only after proof. A
// pending address is an email_challenges row with no owner and no password.
// The tests a to j replay the findings in the model README.

const (
	annPW   = "ann-password-1"
	bobPW   = "bob-password-2"
	annMail = "ann@example.test"
	bobMail = "bob@example.test"
)

// newEmailServer is the full server with no rate limit, so a test can send
// more requests than the per-IP cap of the password routes.
func newEmailServer(t *testing.T, c *cluster, set ...func(*httpapi.Deps)) (*httptest.Server, *mailer.Recorder) {
	t.Helper()
	return newFullStackServerWith(t, c, func(d *httpapi.Deps) {
		d.Limiter = branchAllowAllLimiter{}
		for _, f := range set {
			f(d)
		}
	})
}

// verifyEmail posts /v1/auth/verify and returns the status and the player id.
// An empty token sends no session header.
func verifyEmail(t *testing.T, srvURL, apiKey, token, email, code, password string) (int, int64) {
	t.Helper()
	body := map[string]string{"email": email, "code": code, "password": password}
	var resp *http.Response
	var raw []byte
	if token == "" {
		resp, raw = doJSON(t, http.MethodPost, srvURL+"/v1/auth/verify", apiKey, body)
	} else {
		resp, raw = authedReq(t, http.MethodPost, srvURL+"/v1/auth/verify", apiKey, token, body)
	}
	var out struct {
		PlayerID int64 `json:"player_id"`
	}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out.PlayerID
}

func signupEmail(t *testing.T, srvURL, apiKey, email, password string) {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, srvURL+"/v1/auth/signup", apiKey,
		map[string]string{"email": email, "password": password})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
}

func resendCode(t *testing.T, srvURL, apiKey, email string) {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, srvURL+"/v1/auth/verify/resend", apiKey,
		map[string]string{"email": email})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
}

func patchEmail(t *testing.T, srvURL, apiKey, token, email string) int {
	t.Helper()
	resp, _ := authedReq(t, http.MethodPatch, srvURL+"/v1/profile", apiKey, token,
		map[string]string{"email": email})
	return resp.StatusCode
}

// emailHolders returns the ids of the players that have email as a proven
// address.
func emailHolders(t *testing.T, c *cluster, email string) []int64 {
	t.Helper()
	rows, err := c.bootstrapPool.Query(context.Background(),
		`SELECT id FROM project_players WHERE email = $1 AND email_verified_at IS NOT NULL ORDER BY id`, email)
	require.NoError(t, err)
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func countSQL(t *testing.T, c *cluster, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func playerCount(t *testing.T, c *cluster) int {
	t.Helper()
	return countSQL(t, c, `SELECT count(*) FROM project_players`)
}

func challengeCount(t *testing.T, c *cluster, email string) int {
	t.Helper()
	return countSQL(t, c, `SELECT count(*) FROM email_challenges WHERE email = $1`, email)
}

// setChallenge changes the challenge of email, for example to move a
// timestamp into the past.
func setChallenge(t *testing.T, c *cluster, email, set string) {
	t.Helper()
	tag, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE email_challenges SET `+set+` WHERE email = $1`, email)
	require.NoError(t, err)
	require.Equal(t, int64(1), tag.RowsAffected(), "no challenge for %s", email)
}

const afterCooldown = `last_sent_at = now() - interval '2 minutes'`

var challengeSalt = []byte("0123456789abcdef")

// putChallenge stores a live code for email, as a mint does. The test servers
// have no signing key.
func putChallenge(t *testing.T, c *cluster, email, code string) {
	t.Helper()
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO email_challenges (tenant_id, project_id, email, code_hash, salt, expires_at, last_sent_at)
		 SELECT tenant_id, id, $1, $2, $3, now() + interval '15 minutes', now() FROM projects ORDER BY id LIMIT 1`,
		email, verifycode.HashCode(nil, challengeSalt, code), challengeSalt)
	require.NoError(t, err)
}

// generatedCode returns an email code as the server makes it.
func generatedCode(t *testing.T) string {
	t.Helper()
	code, err := verifycode.GenerateCode()
	require.NoError(t, err)
	return code
}

// codeMails counts the mails that carry a verification code.
func codeMails(rec *mailer.Recorder) int {
	n := 0
	for _, m := range rec.Snapshot() {
		if strings.Contains(m.Body, "verification code is ") {
			n++
		}
	}
	return n
}

// a. A player links the address of another person. The owner of the mailbox
// verifies and gets a new player. The row of the first player gets nothing.
func TestEmailV2_a_a_linked_address_should_go_to_the_owner_of_the_mailbox(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	annTok, annID := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := linkEmail(t, srv.URL, "k", annTok, bobMail, annPW)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := latestVerifyCode(t, rec)

	squatter, _ := verifyEmail(t, srv.URL, "k", annTok, bobMail, wrongCode(code), annPW)
	owner, bobID := verifyEmail(t, srv.URL, "k", "", bobMail, code, bobPW)

	require.Equal(t, []int{http.StatusBadRequest, http.StatusOK}, []int{squatter, owner})
	assert.NotEqual(t, annID, bobID)
	assert.Nil(t, playerEmail(t, c, annID))
	assert.Equal(t, []int64{bobID}, emailHolders(t, c, bobMail))
	assert.Equal(t, []int{http.StatusOK, http.StatusUnauthorized},
		[]int{loginStatus(t, srv.URL, "k", bobMail, bobPW), loginStatus(t, srv.URL, "k", bobMail, annPW)})
	resp, body = linkEmail(t, srv.URL, "k", annTok, bobMail, annPW)
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
}

// b. Signup stores no player and no password. Only the password in verify
// counts.
func TestEmailV2_b_signup_should_store_no_player_and_no_password(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	slots := func() int {
		return countSQL(t, c, `SELECT player_count FROM tenants WHERE id = $1`, tenantID)
	}

	signupEmail(t, srv.URL, "k", bobMail, annPW)

	require.Equal(t, []int{0, 0}, []int{playerCount(t, c), slots()})
	require.Equal(t, 1, challengeCount(t, c, bobMail))
	status, _ := verifyEmail(t, srv.URL, "k", "", bobMail, latestVerifyCode(t, rec), bobPW)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []int{1, 1, 0}, []int{playerCount(t, c), slots(), challengeCount(t, c, bobMail)})
	assert.Equal(t, []int{http.StatusUnauthorized, http.StatusOK},
		[]int{loginStatus(t, srv.URL, "k", bobMail, annPW), loginStatus(t, srv.URL, "k", bobMail, bobPW)})
}

// c. A second signup while the code is live changes nothing. A verify that
// read the old code fails when a new code replaced it before the write; the
// newest code works.
func TestEmailV2_c_a_verify_that_read_a_replaced_code_should_fail(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	signupEmail(t, srv.URL, "k", bobMail, bobPW)
	signupEmail(t, srv.URL, "k", bobMail, annPW)
	require.Equal(t, 1, codeMails(rec), "a signup while the code is live must not mail")
	oldCode := latestVerifyCode(t, rec)
	newCode := wrongCode(oldCode)
	remint := fmt.Sprintf(`UPDATE email_challenges SET code_hash = '\x%x', salt = '\x%x', attempts = 0
		WHERE email = '%s'`, verifycode.HashCode(nil, challengeSalt, newCode), challengeSalt, bobMail)

	stale := raceAgainstCommit(t, c, "email_challenges", remint, func() int {
		status, _ := verifyEmail(t, srv.URL, "k", "", bobMail, oldCode, bobPW)
		return status
	})

	require.Equal(t, []any{http.StatusBadRequest, []int64{}, 1},
		[]any{stale, emailHolders(t, c, bobMail), challengeCount(t, c, bobMail)})
	newest, _ := verifyEmail(t, srv.URL, "k", "", bobMail, newCode, bobPW)
	assert.Equal(t, http.StatusOK, newest)
}

// d. A reset code for the own address does not count for an address that the
// player sets in the profile: the row keeps its email until the proof.
func TestEmailV2_d_a_profile_change_should_keep_the_email_until_the_proof(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	ann := signupVerifiedPlayer(t, srv.URL, "k", rec, annMail, annPW)
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "k",
		map[string]string{"email": annMail})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	resetCode := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)

	require.Equal(t, http.StatusAccepted, patchEmail(t, srv.URL, "k", ann.AccessToken, bobMail))

	require.Equal(t, []int64{ann.PlayerID}, emailHolders(t, c, annMail), "the row must keep its proven email")
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "k",
		map[string]string{"email": bobMail, "code": resetCode, "new_password": "thief-password-9"})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	assert.Empty(t, emailHolders(t, c, bobMail))
	assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "k", annMail, annPW))
}

// e. A stolen session of a player with a password can mint a code, but it
// cannot verify: verify needs the current password. The owner can.
func TestEmailV2_e_a_session_alone_should_not_change_the_email_of_a_player_with_a_password(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	ann := signupVerifiedPlayer(t, srv.URL, "k", rec, annMail, annPW)
	stolen := ann.AccessToken

	resp, body := linkEmail(t, srv.URL, "k", stolen, bobMail, bobPW)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	require.Equal(t, http.StatusAccepted, patchEmail(t, srv.URL, "k", stolen, bobMail))
	code := latestVerifyCode(t, rec)
	thief, _ := verifyEmail(t, srv.URL, "k", stolen, bobMail, code, bobPW)

	require.Equal(t, http.StatusBadRequest, thief)
	require.Equal(t, []int64{ann.PlayerID}, emailHolders(t, c, annMail))
	require.Empty(t, emailHolders(t, c, bobMail))
	// The owner changes the email with the current password.
	owner, id := verifyEmail(t, srv.URL, "k", ann.AccessToken, bobMail, code, annPW)
	assert.Equal(t, []any{http.StatusOK, ann.PlayerID}, []any{owner, id})
	assert.Equal(t, []int64{ann.PlayerID}, emailHolders(t, c, bobMail))
	assert.Equal(t, []int{http.StatusOK, http.StatusUnauthorized},
		[]int{loginStatus(t, srv.URL, "k", bobMail, annPW), loginStatus(t, srv.URL, "k", annMail, annPW)})
}

// e. A stolen session of a player with an email and an account and no
// password (an invited player) must not set credentials through verify.
func TestEmailV2_e_a_session_alone_should_not_set_credentials_on_an_invited_player(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	stolen, id := anonymousLoginWithID(t, srv.URL, "k")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`WITH a AS (INSERT INTO player_accounts (email, email_verified_at) VALUES ($2, now()) RETURNING id)
		 UPDATE project_players SET player_account_id = a.id, email = $2, email_verified_at = now()
		 FROM a WHERE project_players.id = $1`, id, annMail)
	require.NoError(t, err)
	signupEmail(t, srv.URL, "k", bobMail, bobPW)

	status, _ := verifyEmail(t, srv.URL, "k", stolen, bobMail, latestVerifyCode(t, rec), bobPW)

	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, []int64{id}, emailHolders(t, c, annMail))
	assert.Empty(t, emailHolders(t, c, bobMail))
	assert.Equal(t, 0, countSQL(t, c, `SELECT count(*) FROM project_players WHERE password_hash IS NOT NULL`))
}

// f. The guess budget is for the address. Guesses with no session and with a
// session, across new codes, use the same budget, and the lock is for the
// address.
func TestEmailV2_f_the_guess_budget_should_follow_the_address(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	annTok, _ := anonymousLoginWithID(t, srv.URL, "k")
	signupEmail(t, srv.URL, "k", bobMail, bobPW)
	guess := func(token string) int {
		status, _ := verifyEmail(t, srv.URL, "k", token, bobMail, wrongCode(latestVerifyCode(t, rec)), annPW)
		return status
	}
	newCode := func() {
		setChallenge(t, c, bobMail, afterCooldown)
		before := codeMails(rec)
		resendCode(t, srv.URL, "k", bobMail)
		require.Equal(t, before+1, codeMails(rec))
	}
	lifetime := func() int {
		return countSQL(t, c, `SELECT lifetime_attempts FROM email_challenges WHERE email = $1`, bobMail)
	}

	for range 5 {
		require.Equal(t, http.StatusBadRequest, guess(""))
	}
	// The code is used up for each caller.
	require.Equal(t, []int{http.StatusTooManyRequests, http.StatusTooManyRequests, 5},
		[]int{guess(annTok), guess(""), lifetime()})
	for _, token := range []string{annTok, ""} {
		newCode()
		for range 5 {
			require.Equal(t, http.StatusBadRequest, guess(token))
		}
	}
	newCode()
	for range 4 {
		require.Equal(t, http.StatusBadRequest, guess(annTok))
	}
	// Guess 20 for the address locks it.
	require.Equal(t, []int{http.StatusTooManyRequests, 20, 1},
		[]int{guess(annTok), lifetime(),
			countSQL(t, c, `SELECT count(*) FROM email_challenges WHERE email = $1 AND locked_until > now() + interval '23 hours'`, bobMail)})

	// A locked address gets no new code and accepts no code.
	mails := codeMails(rec)
	setChallenge(t, c, bobMail, afterCooldown+`, expires_at = now() - interval '1 minute'`)
	signupEmail(t, srv.URL, "k", bobMail, bobPW)
	resendCode(t, srv.URL, "k", bobMail)
	setChallenge(t, c, bobMail, `expires_at = now() + interval '10 minutes', attempts = 0`)
	right, _ := verifyEmail(t, srv.URL, "k", "", bobMail, latestVerifyCode(t, rec), bobPW)
	assert.Equal(t, []any{mails, http.StatusTooManyRequests, []int64{}},
		[]any{codeMails(rec), right, emailHolders(t, c, bobMail)})
}

// g. A disabled or unlinked player with a proven email has no way in, and no
// second player gets its address.
func TestEmailV2_g_a_blocked_player_with_a_proven_email_should_have_no_way_in(t *testing.T) {
	blocks := map[string]string{
		"disabled": `UPDATE project_players SET disabled_at = now(), session_epoch = session_epoch + 1 WHERE id = $1`,
		"unlinked": `UPDATE project_players SET unlinked_at = now(), player_account_id = NULL,
			session_epoch = session_epoch + 1 WHERE id = $1`,
	}
	for name, block := range blocks {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			srv, rec := newEmailServer(t, c)
			ann := signupVerifiedPlayer(t, srv.URL, "k", rec, annMail, annPW)
			resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "k",
				map[string]string{"email": annMail})
			require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
			resetCode := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)
			// A code for the address that is still live, for example from a link
			// that another player started.
			liveCode := generatedCode(t)
			putChallenge(t, c, annMail, liveCode)
			_, err := c.bootstrapPool.Exec(context.Background(), block, ann.PlayerID)
			require.NoError(t, err)
			mails := len(rec.Sent)

			login := loginStatus(t, srv.URL, "k", annMail, annPW)
			request, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "k",
				map[string]string{"email": annMail})
			resetMails := len(rec.Sent) - mails
			confirm, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "k",
				map[string]string{"email": annMail, "code": resetCode, "new_password": "new-password-3"})
			signupEmail(t, srv.URL, "k", annMail, annPW)
			withSession, _ := verifyEmail(t, srv.URL, "k", ann.AccessToken, annMail, liveCode, annPW)
			noSession, _ := verifyEmail(t, srv.URL, "k", "", annMail, liveCode, annPW)

			assert.Equal(t, []int{http.StatusUnauthorized, http.StatusAccepted, 0, http.StatusBadRequest,
				0, http.StatusUnauthorized, http.StatusBadRequest, 1},
				[]int{login, request.StatusCode, resetMails, confirm.StatusCode,
					codeMails(rec) - 1, withSession, noSession, playerCount(t, c)})
		})
	}
}

// g. A disabled player with no proven email: its owner can sign up again. A
// pending address has no owner, so the server cannot refuse this (accepted
// in the design).
func TestEmailV2_g_a_disabled_player_with_no_proven_email_can_sign_up_again(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	tok, oldID := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := linkEmail(t, srv.URL, "k", tok, annMail, annPW)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	disablePlayer(t, c, oldID)

	status, newID := verifyEmail(t, srv.URL, "k", "", annMail, latestVerifyCode(t, rec), annPW)

	require.Equal(t, http.StatusOK, status)
	assert.NotEqual(t, oldID, newID)
	assert.Equal(t, []int64{newID}, emailHolders(t, c, annMail))
	assert.Nil(t, playerEmail(t, c, oldID))
}

// h. Two verifies for one address at the same time, one with a session and
// one without: one of them gets the address.
func TestEmailV2_h_two_verifies_for_one_address_should_give_it_to_one_player(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	signupEmail(t, srv.URL, "k", bobMail, bobPW)
	code := latestVerifyCode(t, rec)

	statuses := make([]int, 2)
	var wg sync.WaitGroup
	for i, token := range []string{tok, ""} {
		wg.Go(func() {
			statuses[i], _ = verifyEmail(t, srv.URL, "k", token, bobMail, code, bobPW)
		})
	}
	wg.Wait()

	ok := 0
	for _, s := range statuses {
		if s == http.StatusOK {
			ok++
			continue
		}
		// 429: the second request found the challenge gone at its attempt count.
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusTooManyRequests}, s)
	}
	assert.Equal(t, []int{1, 1, 0}, []int{ok, len(emailHolders(t, c, bobMail)), challengeCount(t, c, bobMail)}, "%v", statuses)
}

// h. The owner and a thief hold the session of one player with no
// credentials. Each verifies an own address. The first write gets the player;
// the write of the second must not replace the email.
func TestEmailV2_h_a_second_verify_on_one_player_should_not_replace_the_email(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	tok, id := anonymousLoginWithID(t, srv.URL, "k")
	signupEmail(t, srv.URL, "k", bobMail, bobPW)
	code := latestVerifyCode(t, rec)
	// The write of the owner's verify, not committed yet.
	ownerWrite := fmt.Sprintf(`UPDATE project_players SET email = '%s', email_verified_at = now(),
		password_hash = '\x01' WHERE id = %d`, annMail, id)

	thief := raceAgainstCommit(t, c, "project_players", ownerWrite, func() int {
		status, _ := verifyEmail(t, srv.URL, "k", tok, bobMail, code, bobPW)
		return status
	})

	require.Equal(t, http.StatusBadRequest, thief)
	assert.Equal(t, []int64{id}, emailHolders(t, c, annMail))
	assert.Empty(t, emailHolders(t, c, bobMail))
	// The address of the second caller is not held: its code still makes a player.
	own, newID := verifyEmail(t, srv.URL, "k", "", bobMail, code, bobPW)
	assert.Equal(t, []any{http.StatusOK, true}, []any{own, newID != id})
}

// i. A player with a session and a caller with no session have the same live
// code. The first write gets the address, never the two.
func TestEmailV2_i_one_code_should_give_the_address_to_one_caller(t *testing.T) {
	for _, first := range []string{"no_session", "session"} {
		t.Run(first+"_first", func(t *testing.T) {
			c := startCluster(t)
			seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			srv, rec := newEmailServer(t, c)
			annTok, annID := anonymousLoginWithID(t, srv.URL, "k")
			resp, body := linkEmail(t, srv.URL, "k", annTok, bobMail, annPW)
			require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
			code := latestVerifyCode(t, rec)

			var winner, loser int
			var winnerID int64
			if first == "session" {
				winner, winnerID = verifyEmail(t, srv.URL, "k", annTok, bobMail, code, annPW)
				loser, _ = verifyEmail(t, srv.URL, "k", "", bobMail, code, bobPW)
				assert.Equal(t, annID, winnerID)
			} else {
				winner, winnerID = verifyEmail(t, srv.URL, "k", "", bobMail, code, bobPW)
				loser, _ = verifyEmail(t, srv.URL, "k", annTok, bobMail, code, annPW)
				assert.NotEqual(t, annID, winnerID)
			}

			assert.Equal(t, []any{http.StatusOK, http.StatusBadRequest, []int64{winnerID}},
				[]any{winner, loser, emailHolders(t, c, bobMail)})
		})
	}
}

// j. No address is held. Another caller links the address, signs up for it,
// guesses and asks for new codes. The owner of the mailbox still finishes a
// signup with the newest code.
func TestEmailV2_j_the_owner_of_a_mailbox_should_always_finish_a_signup(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	annTok, _ := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := linkEmail(t, srv.URL, "k", annTok, bobMail, annPW)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	signupEmail(t, srv.URL, "k", bobMail, annPW)
	for range 3 {
		verifyEmail(t, srv.URL, "k", annTok, bobMail, wrongCode(latestVerifyCode(t, rec)), annPW)
	}
	setChallenge(t, c, bobMail, afterCooldown)
	resendCode(t, srv.URL, "k", bobMail)

	setChallenge(t, c, bobMail, afterCooldown)
	resendCode(t, srv.URL, "k", bobMail)
	status, bobID := verifyEmail(t, srv.URL, "k", "", bobMail, latestVerifyCode(t, rec), bobPW)

	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []int64{bobID}, emailHolders(t, c, bobMail))
	assert.Equal(t, []int{http.StatusOK, http.StatusUnauthorized},
		[]int{loginStatus(t, srv.URL, "k", bobMail, bobPW), loginStatus(t, srv.URL, "k", bobMail, annPW)})
}

// Verify with no session creates a player, so it is a signup: the signup
// switch refuses it. Verify with a session is not a signup.
func TestEmailV2_verify_with_no_session_should_obey_the_signup_switch(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c, func(d *httpapi.Deps) { d.PlayerSignupDisabled = true })
	tok, id := anonymousLoginWithID(t, srv.URL, "k")
	resp, body := linkEmail(t, srv.URL, "k", tok, annMail, annPW)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := latestVerifyCode(t, rec)

	noSession, _ := verifyEmail(t, srv.URL, "k", "", annMail, code, annPW)
	// A session does not open signup itself.
	signup, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/signup", "k", tok,
		map[string]string{"email": bobMail, "password": bobPW})

	require.Equal(t, []int{http.StatusForbidden, http.StatusForbidden, 1, 0},
		[]int{noSession, signup.StatusCode, playerCount(t, c), challengeCount(t, c, bobMail)})
	withSession, got := verifyEmail(t, srv.URL, "k", tok, annMail, code, annPW)
	assert.Equal(t, []any{http.StatusOK, id}, []any{withSession, got})
}

// Verify with no session takes the player slot that signup took before: at
// the limit it answers 403 and makes no player. Signup itself takes no slot.
func TestEmailV2_verify_with_no_session_should_check_and_take_the_player_quota(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	setCount := func(n int) {
		_, err := c.bootstrapPool.Exec(context.Background(),
			`UPDATE tenants SET enforce_quotas = true, player_count = $2 WHERE id = $1`, tenantID, n)
		require.NoError(t, err)
	}
	setCount(1_000_000_000)

	signupEmail(t, srv.URL, "k", annMail, annPW)
	code := latestVerifyCode(t, rec)
	atLimit, _ := verifyEmail(t, srv.URL, "k", "", annMail, code, annPW)

	require.Equal(t, []int{http.StatusForbidden, 0, 1}, []int{atLimit, playerCount(t, c), challengeCount(t, c, annMail)})
	setCount(0)
	free, _ := verifyEmail(t, srv.URL, "k", "", annMail, code, annPW)
	assert.Equal(t, []int{http.StatusOK, 1},
		[]int{free, countSQL(t, c, `SELECT player_count FROM tenants WHERE id = $1`, tenantID)})
}

// The session on verify is optional, not lenient: a session header that is
// not valid gets 401. It must not continue as a verify with no session, or a
// link would end as a new player.
func TestEmailV2_verify_should_refuse_a_bad_session_header(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	seedProjectWithAPIKey(t, c, tenantID, "k-other-project")
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k-other-tenant")
	srv, rec := newEmailServer(t, c)
	stale, staleID := anonymousLoginWithID(t, srv.URL, "k")
	bumpPlayerEpoch(t, c, staleID)
	_, expiredID := anonymousLoginWithID(t, srv.URL, "k")
	otherProject, _ := anonymousLoginWithID(t, srv.URL, "k-other-project")
	otherTenant, _ := anonymousLoginWithID(t, srv.URL, "k-other-tenant")
	signupEmail(t, srv.URL, "k", annMail, annPW)
	code := latestVerifyCode(t, rec)
	players := playerCount(t, c)
	tokens := map[string]string{
		"malformed":     "not-a-token",
		"empty":         "",
		"expired":       signExpiredSession(t, tenantID, projectID, expiredID),
		"stale_epoch":   stale,
		"other_project": otherProject,
		"other_tenant":  otherTenant,
	}

	got := map[string]int{}
	for name, token := range tokens {
		// authedReq sends the header also when the token is empty.
		resp, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/verify", "k", token,
			map[string]string{"email": annMail, "code": code, "password": annPW})
		got[name] = resp.StatusCode
	}

	want := map[string]int{}
	for name := range tokens {
		want[name] = http.StatusUnauthorized
	}
	assert.Equal(t, want, got)
	assert.Equal(t, []int{players, 0}, []int{playerCount(t, c),
		countSQL(t, c, `SELECT attempts FROM email_challenges WHERE email = $1`, annMail)})
}

// Reset codes and verification codes stay apart: verify refuses a reset code,
// and reset confirm refuses a verification code.
func TestEmailV2_reset_and_verification_codes_should_not_replace_each_other(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	ann := signupVerifiedPlayer(t, srv.URL, "k", rec, annMail, annPW)
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "k",
		map[string]string{"email": annMail})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	resetCode := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)
	verifyCode := wrongCode(resetCode)
	putChallenge(t, c, annMail, verifyCode)

	noSession, _ := verifyEmail(t, srv.URL, "k", "", annMail, resetCode, annPW)
	withSession, _ := verifyEmail(t, srv.URL, "k", ann.AccessToken, annMail, resetCode, annPW)
	confirm, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", "k",
		map[string]string{"email": annMail, "code": verifyCode, "new_password": "new-password-3"})

	assert.Equal(t, []int{http.StatusBadRequest, http.StatusBadRequest, http.StatusBadRequest, http.StatusOK},
		[]int{noSession, withSession, confirm.StatusCode, loginStatus(t, srv.URL, "k", annMail, annPW)})
}

// insertStalePlayer adds a row as the previous release writes it for a
// signup: an unverified email and a password.
func insertStalePlayer(t *testing.T, c *cluster, tenantID, projectID int64, email, password string) int64 {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	var id int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`INSERT INTO project_players (tenant_id, project_id, external_id, email, password_hash,
		     email_verification_code_hash, email_verification_salt, email_verification_expires_at)
		 VALUES ($1, $2, 'user_stale', $3, $4, '\x00', '\x00', now() + interval '15 minutes') RETURNING id`,
		tenantID, projectID, email, hash).Scan(&id))
	return id
}

// Rollout: a row with an unverified email from the previous release counts as
// a row with no email. It must not block the owner of the address.
func TestEmailV2_an_unverified_email_from_the_previous_release_should_not_block_the_address(t *testing.T) {
	const stalePW = "stale-password-1"
	t.Run("signup_verify_login_and_reset", func(t *testing.T) {
		c := startCluster(t)
		tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
		srv, rec := newEmailServer(t, c)
		staleID := insertStalePlayer(t, c, tenantID, projectID, annMail, stalePW)

		// Login and reset see no player for the address.
		login := loginStatus(t, srv.URL, "k", annMail, stalePW)
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", "k",
			map[string]string{"email": annMail})
		require.Equal(t, []int{http.StatusUnauthorized, http.StatusAccepted, 0},
			[]int{login, resp.StatusCode, len(rec.Sent)}, string(body))

		signupEmail(t, srv.URL, "k", annMail, annPW)
		status, id := verifyEmail(t, srv.URL, "k", "", annMail, latestVerifyCode(t, rec), annPW)

		require.Equal(t, http.StatusOK, status)
		assert.Equal(t, []int64{id}, emailHolders(t, c, annMail))
		assert.Nil(t, playerEmail(t, c, staleID))
		assert.Equal(t, []int{http.StatusOK, http.StatusUnauthorized},
			[]int{loginStatus(t, srv.URL, "k", annMail, annPW), loginStatus(t, srv.URL, "k", annMail, stalePW)})
		assert.Equal(t, http.StatusNoContent, resetPassword(t, srv.URL, "k", rec, annMail, "ann-password-new"))
		assert.Equal(t, http.StatusOK, loginStatus(t, srv.URL, "k", annMail, "ann-password-new"))
	})
	t.Run("link_and_profile_change", func(t *testing.T) {
		c := startCluster(t)
		tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
		srv, rec := newEmailServer(t, c)
		insertStalePlayer(t, c, tenantID, projectID, annMail, stalePW)
		insertStalePlayer2 := func(email string) {
			_, err := c.bootstrapPool.Exec(context.Background(),
				`INSERT INTO project_players (tenant_id, project_id, external_id, email)
				 VALUES ($1, $2, 'user_stale2', $3)`, tenantID, projectID, email)
			require.NoError(t, err)
		}
		insertStalePlayer2(bobMail)
		tok, id := anonymousLoginWithID(t, srv.URL, "k")
		bob := signupVerifiedPlayer(t, srv.URL, "k", rec, "bob-old@example.test", bobPW)
		// The previous release also lets a player with no password set an
		// unverified email on its own row.
		_, err := c.bootstrapPool.Exec(context.Background(),
			`UPDATE project_players SET email = 'typed@example.test' WHERE id = $1`, id)
		require.NoError(t, err)

		resp, body := linkEmail(t, srv.URL, "k", tok, annMail, annPW)
		require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
		linked, linkedID := verifyEmail(t, srv.URL, "k", tok, annMail, latestVerifyCode(t, rec), annPW)
		require.Equal(t, http.StatusAccepted, patchEmail(t, srv.URL, "k", bob.AccessToken, bobMail))
		changed, changedID := verifyEmail(t, srv.URL, "k", bob.AccessToken, bobMail, latestVerifyCode(t, rec), bobPW)

		assert.Equal(t, []any{http.StatusOK, id, http.StatusOK, bob.PlayerID}, []any{linked, linkedID, changed, changedID})
		assert.Equal(t, [][]int64{{id}, {bob.PlayerID}}, [][]int64{emailHolders(t, c, annMail), emailHolders(t, c, bobMail)})
	})
	t.Run("invite_accept", func(t *testing.T) {
		c := startCluster(t)
		tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
		adminID := seedControlPanelUser(t, c, "admin@example.com", "correct-horse-battery-staple", false)
		seedControlPanelMembership(t, c, adminID, tenantID, "admin")
		srv, rec := newControlPanelAndPlayerServer(t, c)
		staleID := insertStalePlayer(t, c, tenantID, projectID, annMail, stalePW)
		cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.com", "correct-horse-battery-staple")

		invitePlayerAndAccept(t, srv.URL, rec, cookie, csrf, tenantID, projectID, annMail, annPW)

		holders := emailHolders(t, c, annMail)
		require.Len(t, holders, 1)
		assert.NotEqual(t, staleID, holders[0])
		assert.Nil(t, playerEmail(t, c, staleID))
		assert.Nil(t, playerAccountID(t, c, staleID))
	})
}

// Each mint is one guarded statement: parallel signups and links for one
// address send one mail and store one challenge.
func TestEmailV2_parallel_mints_for_one_address_should_send_one_mail(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	var tokens []string
	for range 3 {
		tok, _ := anonymousLoginWithID(t, srv.URL, "k")
		tokens = append(tokens, tok)
	}

	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() { signupEmail(t, srv.URL, "k", annMail, annPW) })
	}
	for _, tok := range tokens {
		wg.Go(func() { linkEmail(t, srv.URL, "k", tok, annMail, annPW) })
	}
	wg.Wait()

	assert.Equal(t, []int{1, 1, 0},
		[]int{len(rec.Snapshot()), challengeCount(t, c, annMail),
			countSQL(t, c, `SELECT count(*) FROM project_players WHERE email IS NOT NULL`)})
}

// A code that has expired is refused, and a new signup then mints a new one.
func TestEmailV2_an_expired_code_should_be_refused(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	signupEmail(t, srv.URL, "k", annMail, annPW)
	oldCode := latestVerifyCode(t, rec)
	setChallenge(t, c, annMail, `expires_at = now() - interval '1 second'`)

	expired, _ := verifyEmail(t, srv.URL, "k", "", annMail, oldCode, annPW)

	require.Equal(t, []any{http.StatusBadRequest, []int64{}}, []any{expired, emailHolders(t, c, annMail)})
	signupEmail(t, srv.URL, "k", annMail, annPW)
	require.Equal(t, 2, codeMails(rec), "a signup after the expiry must mail a new code")
	fresh, _ := verifyEmail(t, srv.URL, "k", "", annMail, latestVerifyCode(t, rec), annPW)
	assert.Equal(t, http.StatusOK, fresh)
}

// The 24 h lock refuses the right code and each mint. When it has ended, the
// lifetime budget starts again and the code works.
func TestEmailV2_the_lock_should_end_and_restart_the_budget(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	signupEmail(t, srv.URL, "k", annMail, annPW)
	code := latestVerifyCode(t, rec)
	setChallenge(t, c, annMail, `lifetime_attempts = 20, locked_until = now() + interval '1 hour', `+afterCooldown)

	locked, _ := verifyEmail(t, srv.URL, "k", "", annMail, code, annPW)
	resendCode(t, srv.URL, "k", annMail)

	require.Equal(t, []int{http.StatusTooManyRequests, 1}, []int{locked, codeMails(rec)})
	setChallenge(t, c, annMail, `locked_until = now() - interval '1 second'`)
	wrong, _ := verifyEmail(t, srv.URL, "k", "", annMail, wrongCode(code), annPW)
	require.Equal(t, []int{http.StatusBadRequest, 1}, []int{wrong,
		countSQL(t, c, `SELECT lifetime_attempts FROM email_challenges WHERE email = $1 AND locked_until IS NULL`, annMail)})
	right, _ := verifyEmail(t, srv.URL, "k", "", annMail, code, annPW)
	assert.Equal(t, http.StatusOK, right)
}

// Signup, link and profile change mint only when no code is live (15
// minutes). Resend mints a new code after its cooldown of one minute.
func TestEmailV2_the_resend_cooldown_should_be_shorter_than_the_code_lifetime(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "k")
	bob := signupVerifiedPlayer(t, srv.URL, "k", rec, bobMail, bobPW)
	base := codeMails(rec)
	var got []int
	step := func(act func()) {
		act()
		got = append(got, codeMails(rec)-base)
	}

	step(func() { signupEmail(t, srv.URL, "k", annMail, annPW) })                            // 1: first mint
	step(func() { resendCode(t, srv.URL, "k", annMail) })                                    // 1: inside the cooldown
	step(func() { setChallenge(t, c, annMail, afterCooldown) })                              // 1
	step(func() { signupEmail(t, srv.URL, "k", annMail, annPW) })                            // 1: the code is live
	step(func() { linkEmail(t, srv.URL, "k", tok, annMail, annPW) })                         // 1: the code is live
	step(func() { patchEmail(t, srv.URL, "k", bob.AccessToken, annMail) })                   // 1: the code is live
	step(func() { resendCode(t, srv.URL, "k", annMail) })                                    // 2: after the cooldown
	step(func() { resendCode(t, srv.URL, "k", annMail) })                                    // 2: inside the cooldown
	step(func() { setChallenge(t, c, annMail, `expires_at = now() - interval '1 second'`) }) // 2
	step(func() { resendCode(t, srv.URL, "k", annMail) })                                    // 2: resend has its own cooldown
	step(func() { signupEmail(t, srv.URL, "k", annMail, annPW) })                            // 3: the code has expired
	step(func() { resendCode(t, srv.URL, "k", "nobody@example.test") })                      // 3: no challenge, no mint
	step(func() { signupEmail(t, srv.URL, "k", bobMail, annPW) })                            // 3: a proven address gets a notice
	assert.Equal(t, []int{1, 1, 1, 1, 1, 1, 2, 2, 2, 2, 3, 3, 3}, got)
	assert.Equal(t, 0, challengeCount(t, c, bobMail))
}

// A challenge can outlive the proof of its address (an invite proves it, or a
// mint lands after a parallel verify). Resend must not mail that address.
func TestEmailV2_resend_should_not_mail_a_proven_address(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	signupVerifiedPlayer(t, srv.URL, "k", rec, bobMail, bobPW)
	putChallenge(t, c, bobMail, generatedCode(t))
	setChallenge(t, c, bobMail, afterCooldown)
	base := codeMails(rec)

	resendCode(t, srv.URL, "k", bobMail)

	assert.Equal(t, 0, codeMails(rec)-base)
}

// An email code has exactly 8 digits, and all of them count.
func TestEmailV2_verify_should_accept_a_code_that_starts_with_zeros(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newEmailServer(t, c)
	putChallenge(t, c, annMail, "00012345")

	status, _ := verifyEmail(t, srv.URL, "k", "", annMail, "00012345", annPW)

	assert.Equal(t, http.StatusOK, status)
}

// A 6-digit code from before the change to 8 digits is refused, though its
// hash is in the row. The schema refuses it before the handler runs, so no
// attempt is spent. The person asks for a new code.
func TestEmailV2_verify_should_refuse_a_6_digit_code_that_matches_the_stored_hash(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newEmailServer(t, c)
	putChallenge(t, c, annMail, "123456")

	status, _ := verifyEmail(t, srv.URL, "k", "", annMail, "123456", annPW)

	unused := countSQL(t, c, `SELECT count(*) FROM email_challenges WHERE email = $1 AND attempts = 0`, annMail)
	assert.Equal(t, []int{http.StatusUnprocessableEntity, 1, 0}, []int{status, unused, playerCount(t, c)})
}

// A Steam or custom-token identity is an owner. A session alone must not add
// an email and a password to such a player: verify asks for a fresh proof of
// the identity.

// verifyWithProof posts verify with the session and one more body field.
func verifyWithProof(t *testing.T, srvURL, token, email, code, password, field, value string) int {
	t.Helper()
	body := map[string]string{"email": email, "code": code, "password": password}
	if field != "" {
		body[field] = value
	}
	resp, _ := authedReq(t, http.MethodPost, srvURL+"/v1/auth/verify", "k", token, body)
	return resp.StatusCode
}

func TestEmailV2_verify_should_need_a_steam_ticket_for_a_steam_player(t *testing.T) {
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	ticketOwner := steamTestID
	valve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(valveOK(ticketOwner, false, false)))
	}))
	t.Cleanup(valve.Close)
	var cipher *secretseal.Cipher
	srv, rec := newEmailServer(t, c, func(d *httpapi.Deps) {
		var err error
		cipher, err = secretseal.Load(context.Background(), plainStore(t, d.Pool), "")
		require.NoError(t, err)
		d.CredentialCipher = cipher
		d.SteamAuth = &steamauth.Client{BaseURL: valve.URL}
	})
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)
	resp, body := postSteamAuth(t, srv.URL, "k", steamTestTicket)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var stolen steamSessionBody
	require.NoError(t, json.Unmarshal(body, &stolen))
	signupEmail(t, srv.URL, "k", bobMail, bobPW)
	code := latestVerifyCode(t, rec)

	noTicket := verifyWithProof(t, srv.URL, stolen.AccessToken, bobMail, code, bobPW, "", "")
	ticketOwner = "76561198000000001"
	otherAccount := verifyWithProof(t, srv.URL, stolen.AccessToken, bobMail, code, bobPW, "steam_ticket", steamTestTicket)
	afterRefusals := emailHolders(t, c, bobMail)
	ticketOwner = steamTestID
	owner := verifyWithProof(t, srv.URL, stolen.AccessToken, bobMail, code, bobPW, "steam_ticket", steamTestTicket)

	assert.Equal(t, []int{http.StatusBadRequest, http.StatusForbidden, http.StatusOK}, []int{noTicket, otherAccount, owner})
	assert.Empty(t, afterRefusals)
	assert.Equal(t, []int64{stolen.PlayerID}, emailHolders(t, c, bobMail))
}

func TestEmailV2_verify_should_need_a_custom_token_for_a_custom_token_player(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	priv := seedCustomTokenKey(t, c, tenantID)
	srv, rec := newEmailServer(t, c)
	stolen, id := customTokenLogin(t, srv.URL, "k", priv, "studio-user-1")
	signupEmail(t, srv.URL, "k", bobMail, bobPW)
	code := latestVerifyCode(t, rec)

	noToken := verifyWithProof(t, srv.URL, stolen, bobMail, code, bobPW, "", "")
	otherPlayer := verifyWithProof(t, srv.URL, stolen, bobMail, code, bobPW, "custom_token", signCustomToken(t, priv, "studio-user-2"))
	afterRefusals := emailHolders(t, c, bobMail)
	owner := verifyWithProof(t, srv.URL, stolen, bobMail, code, bobPW, "custom_token", signCustomToken(t, priv, "studio-user-1"))

	assert.Equal(t, []int{http.StatusBadRequest, http.StatusForbidden, http.StatusOK}, []int{noToken, otherPlayer, owner})
	assert.Empty(t, afterRefusals)
	assert.Equal(t, []int64{id}, emailHolders(t, c, bobMail))
}

// The kind of an identity (who made the external_id) is a stored fact of the
// player. The text of the id does not say it: a custom token chooses its id
// freely, and before the reserved prefixes it could choose any form.

const (
	hex32           = "0123456789abcdef0123456789abcdef"
	thiefSteamID    = "76561198000000001"
	legacySteamForm = "steam:76561197960265728"
)

// oldCustomPlayer makes a custom-token player as a release from before the
// identity_kind column did: an id of any form, and no stored kind. Its audit
// history says that a custom token made it. Its session stays valid.
func oldCustomPlayer(t *testing.T, c *cluster, srvURL string, priv ed25519.PrivateKey, externalID string) (string, int64) {
	t.Helper()
	tok, id := customTokenLogin(t, srvURL, "k", priv, "studio-old-"+externalID)
	_, err := c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET external_id = $2, identity_kind = NULL WHERE id = $1`, id, externalID)
	require.NoError(t, err)
	return tok, id
}

// A custom token makes no new player with an id in the space of the
// identities that Steam and the server make. An old player with such an id
// keeps its sign-in, and an id that only starts like one (user_42) is free.
func TestCustomToken_should_keep_an_old_player_with_a_reserved_id_and_make_no_new_one(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	priv := seedCustomTokenKey(t, c, tenantID)
	srv, _ := newEmailServer(t, c)
	_, oldID := oldCustomPlayer(t, c, srv.URL, priv, "anon_"+hex32)

	_, again := customTokenLogin(t, srv.URL, "k", priv, "anon_"+hex32)
	var got []int
	for _, id := range []string{"user_" + hex32, "anon_" + hex32[:31] + "0", legacySteamForm, "user_42"} {
		resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "k",
			map[string]string{"token": signCustomToken(t, priv, id)})
		got = append(got, resp.StatusCode)
	}

	assert.Equal(t, oldID, again)
	assert.Equal(t, []int{http.StatusBadRequest, http.StatusBadRequest, http.StatusBadRequest, http.StatusOK}, got)
	assert.Equal(t, 2, playerCount(t, c))
}

// An old custom-token player is a custom-token player whatever its id looks
// like: a short reserved prefix, the exact generated form, or a steam: id.
// Its session alone adds no email and links no Steam account, and its own
// custom token is the proof.
func TestEmailV2_an_old_custom_token_player_should_prove_itself_with_its_token(t *testing.T) {
	for _, externalID := range []string{"user_1001", "anon_" + hex32, "user_" + hex32, legacySteamForm} {
		t.Run(externalID, func(t *testing.T) {
			c := startCluster(t)
			tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
			priv := seedCustomTokenKey(t, c, tenantID)
			srv, rec := newEmailServer(t, c)
			stolen, id := oldCustomPlayer(t, c, srv.URL, priv, externalID)
			signupEmail(t, srv.URL, "k", bobMail, bobPW)
			code := latestVerifyCode(t, rec)

			noProof := verifyWithProof(t, srv.URL, stolen, bobMail, code, bobPW, "", "")
			link, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "k", stolen,
				map[string]string{"ticket": steamTestTicket})
			afterRefusals := emailHolders(t, c, bobMail)
			idAfterRefusals := playerExternalID(t, c, id)
			owner := verifyWithProof(t, srv.URL, stolen, bobMail, code, bobPW, "custom_token", signCustomToken(t, priv, externalID))

			assert.Equal(t, []int{http.StatusBadRequest, http.StatusConflict, http.StatusOK}, []int{noProof, link.StatusCode, owner})
			assert.Empty(t, afterRefusals)
			assert.Equal(t, externalID, idAfterRefusals)
			assert.Equal(t, []int64{id}, emailHolders(t, c, bobMail))
		})
	}
}

// The rule in one table: with a session and nothing else, no player that has
// an owner gets a new way to sign in. Only the player with no owner at all
// (a generated identity, no password, no email, no account) does.
func TestAuth_a_session_alone_should_add_no_sign_in_to_a_player_with_an_owner(t *testing.T) {
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	valve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(valveOK(thiefSteamID, false, false)))
	}))
	t.Cleanup(valve.Close)
	var cipher *secretseal.Cipher
	srv, rec := newEmailServer(t, c, func(d *httpapi.Deps) {
		var err error
		cipher, err = secretseal.Load(context.Background(), plainStore(t, d.Pool), "")
		require.NoError(t, err)
		d.CredentialCipher = cipher
		d.SteamAuth = &steamauth.Client{BaseURL: valve.URL}
	})
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)
	hash, err := bcrypt.GenerateFromPassword([]byte("owner-password-1"), bcrypt.MinCost)
	require.NoError(t, err)

	identities := []struct{ kind, externalID string }{
		{"generated", ""}, // keeps the anon_ id of the sign-in
		{"steam", "steam:7656119796026%04d"},
		{"custom", "studio-%04d"},
		{"custom", "anon_0123456789abcdef0123456789ab%04d"}, // an old id of the generated form
		{"generated", "steam:7656119796027%04d"},            // a Steam link by the previous release: the id changed, the kind did not
	}
	owners := []struct{ name, set string }{
		{"no owner", ""},
		{"password", `password_hash = $2`},
		{"email and account", `email = 'owner' || id || '@example.test', email_verified_at = now(), player_account_id = $3`},
		{"account", `player_account_id = $3`},
	}
	n := 0
	for _, ident := range identities {
		for _, owner := range owners {
			for _, path := range []string{"verify", "steam link"} {
				n++
				t.Run(fmt.Sprintf("%s %s, %s, %s", ident.kind, ident.externalID, owner.name, path), func(t *testing.T) {
					stolen, id := anonymousLoginWithID(t, srv.URL, "k")
					ctx := context.Background()
					if ident.externalID != "" {
						_, err := c.bootstrapPool.Exec(ctx,
							`UPDATE project_players SET external_id = $2, identity_kind = $3 WHERE id = $1`,
							id, fmt.Sprintf(ident.externalID, n), ident.kind)
						require.NoError(t, err)
					}
					if owner.set != "" {
						var accountID string
						require.NoError(t, c.bootstrapPool.QueryRow(ctx,
							`INSERT INTO player_accounts (email, email_verified_at) VALUES ($1, now()) RETURNING id`,
							fmt.Sprintf("account%d@example.test", n)).Scan(&accountID))
						// One statement shape for every owner state: unused parameters are cast.
						_, err := c.bootstrapPool.Exec(ctx,
							`UPDATE project_players SET `+owner.set+` WHERE id = $1 AND ($2::bytea IS NOT NULL) AND ($3::uuid IS NOT NULL)`,
							id, hash, accountID)
						require.NoError(t, err)
					}
					before := playerExternalID(t, c, id)
					thiefMail := fmt.Sprintf("thief%d@example.test", n)
					unowned := ident.externalID == "" && owner.set == ""

					var status int
					if path == "verify" {
						signupEmail(t, srv.URL, "k", thiefMail, bobPW)
						status = verifyWithProof(t, srv.URL, stolen, thiefMail, latestVerifyCode(t, rec), bobPW, "", "")
					} else {
						resp, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "k", stolen,
							map[string]string{"ticket": steamTestTicket})
						status = resp.StatusCode
					}

					gotEmail := len(emailHolders(t, c, thiefMail)) > 0
					gotSteam := playerExternalID(t, c, id) != before
					if unowned {
						assert.True(t, status == http.StatusOK || status == http.StatusNoContent, "status %d", status)
						assert.True(t, gotEmail || gotSteam, "a player with no owner can link")
						return
					}
					assert.GreaterOrEqual(t, status, 400)
					assert.False(t, gotEmail, "the session alone set an email")
					assert.False(t, gotSteam, "the session alone linked Steam")
				})
			}
		}
	}
}

// The rule in one table: a credential opens only a player of its own kind.
// The id does not say the kind. A custom token that names the id of a Steam
// or generated player opens nothing, a Steam ticket opens no custom-token
// player, and neither is a proof for a player of the other kind.
func TestAuth_a_credential_should_open_only_a_player_of_its_own_kind(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	priv := seedCustomTokenKey(t, c, tenantID)
	ticketOwner := steamTestID
	valve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(valveOK(ticketOwner, false, false)))
	}))
	t.Cleanup(valve.Close)
	var cipher *secretseal.Cipher
	srv, rec := newEmailServer(t, c, func(d *httpapi.Deps) {
		var err error
		cipher, err = secretseal.Load(context.Background(), plainStore(t, d.Pool), "")
		require.NoError(t, err)
		d.CredentialCipher = cipher
		d.SteamAuth = &steamauth.Client{BaseURL: valve.URL}
	})
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)

	stored := func(kind string) *string { return &kind }
	const (
		byAnonymous   = iota // the history starts with auth.anonymous
		byCustomToken        // the history starts with auth.custom_token
		byNoSignIn           // email signup, invite accept: no sign-in event made the player
	)
	// The previous release let a custom token sign in to any existing id and
	// wrote auth.custom_token for it. Its Steam link wrote auth.link_steam and
	// did not set the kind.
	tokenLater, linkLater := []string{"auth.custom_token"}, []string{"auth.link_steam"}
	players := []struct {
		name, kind, externalID string   // an empty id keeps the anon_ id of the sign-in
		stored                 *string  // the identity_kind column; nil is a row from before it
		madeBy                 int      // the start of the history
		later                  []string // events after the player was made
	}{
		{"anonymous", "generated", "", stored("generated"), byAnonymous, nil},
		{"email", "generated", "user_0123456789abcdef0123456789ab%04d", stored("generated"), byNoSignIn, nil},
		{"anonymous from before the column, token used on it", "generated", "", nil, byAnonymous, tokenLater},
		{"email from before the column, token used on it", "generated", "user_0123456789abcdef0123456789ab%04d", nil, byNoSignIn, tokenLater},
		{"steam", "steam", "steam:7656119796026%04d", stored("steam"), byAnonymous, nil},
		{"steam link by the previous release", "steam", "steam:7656119796027%04d", stored("generated"), byAnonymous, linkLater},
		{"steam from before the column", "steam", "steam:7656119796028%04d", nil, byAnonymous, nil},
		{"email that linked steam, token used on it first", "steam", "steam:7656119796021%04d", nil, byNoSignIn, []string{"auth.custom_token", "auth.link_steam"}},
		{"custom", "custom", "studio-%04d", stored("custom"), byCustomToken, nil},
		{"old custom with a steam id", "custom", "steam:7656119796029%04d", nil, byCustomToken, nil},
		{"old custom with a steam id, after the sweep", "custom", "steam:7656119796022%04d", stored("custom"), byCustomToken, nil},
		{"old custom with a generated id", "custom", "anon_0123456789abcdef0123456789ab%04d", nil, byCustomToken, nil},
		{"old custom that linked steam", "steam", "steam:7656119796023%04d", nil, byCustomToken, linkLater},
		{"custom that linked steam on the previous release", "steam", "steam:7656119796024%04d", stored("custom"), byCustomToken, linkLater},
	}
	n := 0
	for _, p := range players {
		for _, credential := range []string{"custom", "steam"} {
			if credential == "steam" && !strings.HasPrefix(p.externalID, "steam:") {
				continue // a Steam ticket names only steam: ids
			}
			n++
			t.Run(p.name+", "+credential+" credential", func(t *testing.T) {
				ctx := context.Background()
				var session string
				var id int64
				if p.madeBy == byCustomToken {
					session, id = customTokenLogin(t, srv.URL, "k", priv, fmt.Sprintf("studio-first-%d", n))
				} else {
					session, id = anonymousLoginWithID(t, srv.URL, "k")
				}
				if p.madeBy == byNoSignIn {
					_, err := c.bootstrapPool.Exec(ctx, `DELETE FROM audit_log WHERE actor_user_id = $1`, id)
					require.NoError(t, err)
				}
				for _, action := range p.later {
					_, err := c.bootstrapPool.Exec(ctx,
						`INSERT INTO audit_log (tenant_id, actor_user_id, action) VALUES ($1, $2, $3)`, tenantID, id, action)
					require.NoError(t, err)
				}
				externalID := playerExternalID(t, c, id)
				if p.externalID != "" {
					externalID = fmt.Sprintf(p.externalID, n)
				}
				_, err := c.bootstrapPool.Exec(ctx,
					`UPDATE project_players SET external_id = $2, identity_kind = $3 WHERE id = $1`, id, externalID, p.stored)
				require.NoError(t, err)
				ticketOwner = strings.TrimPrefix(externalID, "steam:")
				playersBefore := playerCount(t, c)

				var resp *http.Response
				var body []byte
				proofField, proof := "custom_token", signCustomToken(t, priv, externalID)
				if credential == "steam" {
					proofField, proof = "steam_ticket", steamTestTicket
					resp, body = postSteamAuth(t, srv.URL, "k", steamTestTicket)
				} else {
					resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "k", map[string]string{"token": proof})
				}

				assert.Equal(t, playersBefore, playerCount(t, c), "the sign-in made a player")
				if credential == p.kind {
					var got steamSessionBody
					require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
					require.NoError(t, json.Unmarshal(body, &got))
					assert.Equal(t, id, got.PlayerID)
					return
				}
				assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(body))
				assert.Contains(t, string(body), "does not sign in with")
				if p.kind == "generated" {
					return // a generated player needs no proof on verify
				}
				mail := fmt.Sprintf("other-kind%d@example.test", n)
				signupEmail(t, srv.URL, "k", mail, bobPW)
				code := latestVerifyCode(t, rec)
				status := verifyWithProof(t, srv.URL, session, mail, code, bobPW, proofField, proof)
				assert.Equal(t, http.StatusBadRequest, status)
				assert.Empty(t, emailHolders(t, c, mail), "a credential of another kind was the proof")
				// The same code with the credential of the player's own kind: the
				// refusal above was for the kind and nothing else.
				ownField, own := "steam_ticket", steamTestTicket
				if p.kind == "custom" {
					ownField, own = "custom_token", signCustomToken(t, priv, externalID)
				}
				assert.Equal(t, http.StatusOK, verifyWithProof(t, srv.URL, session, mail, code, bobPW, ownField, own))
				assert.Equal(t, []int64{id}, emailHolders(t, c, mail))
			})
		}
	}
}

// A studio writes the name of its game ("project-k" here), and a code mail can
// go to any address that a sign-up names, so the sign-up mail and the mail of
// an email change in the profile show no text of the studio.
func TestEmailV2_a_code_mail_should_show_no_text_of_the_studio(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newEmailServer(t, c)
	ann := signupVerifiedPlayer(t, srv.URL, "k", rec, annMail, annPW)

	// Act
	status := patchEmail(t, srv.URL, "k", ann.AccessToken, bobMail)

	// Assert
	var plain []bool
	for _, m := range rec.Snapshot() {
		if strings.Contains(m.Body, "code is ") {
			plain = append(plain, strings.Contains(m.Body, "Type it only in the game where you asked for it.") && !strings.Contains(m.Body, "project-k"))
		}
	}
	assert.Equal(t, []any{http.StatusAccepted, []bool{true, true}}, []any{status, plain})
}
