//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// ── helpers ─────────────────────────────────────────────────────────────────

func linkEmail(t *testing.T, baseURL, apiKey, token, email, password string) (*http.Response, []byte) {
	t.Helper()
	return authedReq(t, http.MethodPost, baseURL+"/v1/auth/link", apiKey, token,
		map[string]string{"email": email, "password": password})
}

func playerAccountID(t *testing.T, c *cluster, playerID int64) *string {
	t.Helper()
	var acc *string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT player_account_id::text FROM project_players WHERE id = $1`, playerID).Scan(&acc))
	return acc
}

func playerEmail(t *testing.T, c *cluster, playerID int64) *string {
	t.Helper()
	var email *string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT email FROM project_players WHERE id = $1`, playerID).Scan(&email))
	return email
}

// ── email linking ───────────────────────────────────────────────────────────

func TestAuthLink_email_full_upgrade_flow(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	srv, rec := newFullStackServer(t, c)

	tok, anonID := anonymousLoginWithID(t, srv.URL, "lk")

	// The anonymous player owns data before linking.
	resp, body := authedReq(t, http.MethodPut, srv.URL+"/v1/storage/objects/save1", "lk", tok,
		map[string]any{"value": map[string]any{"level": 9}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	resp, body = linkEmail(t, srv.URL, "lk", tok, "upgrade@example.com", "supersecret")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	require.Len(t, rec.Sent, 1)
	code := extractVerifyToken(t, rec.Sent[0].Body)

	// The session says which player gets the address.
	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/verify", "lk", tok,
		map[string]string{"email": "upgrade@example.com", "code": code, "password": "supersecret"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	// Second device: log in with the linked credentials.
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "lk",
		map[string]string{"email": "upgrade@example.com", "password": "supersecret"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var session struct {
		AccessToken string `json:"access_token"`
		PlayerID    int64  `json:"player_id"`
	}
	require.NoError(t, json.Unmarshal(body, &session))
	assert.Equal(t, anonID, session.PlayerID, "linking must keep the player id")

	// The pre-link data is intact under the new session.
	resp, body = authedReq(t, http.MethodGet, srv.URL+"/v1/storage/objects/save1", "lk",
		session.AccessToken, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Contains(t, string(body), `"level":9`)

	// Verification attached the global account: display names unlock.
	require.NotNil(t, playerAccountID(t, c, anonID), "verify must attach a player_accounts row")
	resp, body = patchDisplayName(t, srv.URL, "lk", tok, "Upgraded")
	assert.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
}

func TestAuthLink_email_taken_in_project_is_409_and_changes_nothing(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	srv, rec := newFullStackServer(t, c)
	signupVerifiedPlayer(t, srv.URL, "lk", rec, "taken@example.com", "supersecret")
	mails := len(rec.Sent)

	tok, anonID := anonymousLoginWithID(t, srv.URL, "lk")
	resp, body := linkEmail(t, srv.URL, "lk", tok, "taken@example.com", "anotherpass")
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "already in use")
	assert.Nil(t, playerEmail(t, c, anonID), "a rejected link must change nothing")
	assert.Equal(t, mails, len(rec.Sent), "a rejected link must mail nothing")
}

func TestAuthLink_player_with_credentials_is_409(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	srv, rec := newFullStackServer(t, c)

	tok, _ := anonymousLoginWithID(t, srv.URL, "lk")
	resp, body := linkEmail(t, srv.URL, "lk", tok, "first@example.com", "supersecret")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/verify", "lk", tok,
		map[string]string{"email": "first@example.com", "code": latestVerifyCode(t, rec), "password": "supersecret"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	resp, body = linkEmail(t, srv.URL, "lk", tok, "second@example.com", "supersecret")
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "already has sign-in credentials")
}

func TestAuthLink_invalid_input_is_400(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	srv, _ := newFullStackServer(t, c)
	tok, _ := anonymousLoginWithID(t, srv.URL, "lk")

	cases := []struct {
		name, email, password string
	}{
		{"bad_email", "not-an-email", "supersecret"},
		{"short_password", "ok@example.com", "short"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := linkEmail(t, srv.URL, "lk", tok, tc.email, tc.password)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
		})
	}
}

func TestAuthVerify_attaches_existing_global_account(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	srv, rec := newFullStackServer(t, c)

	var existingAcc string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`INSERT INTO player_accounts (email, password_hash, email_verified_at)
		 VALUES ('shared@example.com', '\x00'::bytea, now()) RETURNING id::text`).Scan(&existingAcc))

	tok, anonID := anonymousLoginWithID(t, srv.URL, "lk")
	resp, body := linkEmail(t, srv.URL, "lk", tok, "shared@example.com", "supersecret")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)

	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/verify", "lk", tok,
		map[string]string{"email": "shared@example.com", "code": code, "password": "supersecret"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	acc := playerAccountID(t, c, anonID)
	require.NotNil(t, acc)
	assert.Equal(t, existingAcc, *acc,
		"a proven email must attach to the existing global account, not mint a duplicate")
}

func TestAuthVerify_proven_email_should_take_over_unverified_squatter_account(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	srv, rec := newFullStackServer(t, c)

	// Someone else signed up with this email on the portal but never verified.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO player_accounts (email, password_hash, display_name)
		 VALUES ('victim@example.com', '\x01'::bytea, 'squatter')`)
	require.NoError(t, err)

	tok, anonID := anonymousLoginWithID(t, srv.URL, "lk")
	resp, body := linkEmail(t, srv.URL, "lk", tok, "victim@example.com", "supersecret")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := extractVerifyToken(t, rec.Sent[len(rec.Sent)-1].Body)

	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/verify", "lk", tok,
		map[string]string{"email": "victim@example.com", "code": code, "password": "supersecret"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	var sameHash bool
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT a.password_hash = p.password_hash AND a.email_verified_at IS NOT NULL AND a.display_name IS NULL
		   FROM project_players p JOIN player_accounts a ON a.id = p.player_account_id
		  WHERE p.id = $1`, anonID).Scan(&sameHash))
	assert.True(t, sameHash, "the proven owner's password must replace the squatter's, and the account must be verified")
}

// ── steam linking ───────────────────────────────────────────────────────────

func TestAuthLinkSteam_upgrades_anonymous_identity(t *testing.T) {
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	valve, _ := fakeValveServer(t, valveOK(steamTestID, false, false))
	srv, cipher := newServerWithSteamVerifier(t, c, valve.URL)
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)

	tok, anonID := anonymousLoginWithID(t, srv.URL, "lk")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk", tok,
		map[string]string{"ticket": steamTestTicket})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))

	var externalID string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT external_id FROM project_players WHERE id = $1`, anonID).Scan(&externalID))
	assert.Equal(t, "steam:"+steamTestID, externalID)

	// A later native Steam sign-in resolves to the linked player.
	resp, body = postSteamAuth(t, srv.URL, "lk", steamTestTicket)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out steamSessionBody
	require.NoError(t, json.Unmarshal(body, &out))
	assert.Equal(t, anonID, out.PlayerID)
}

func TestAuthLinkSteam_identity_taken_is_409(t *testing.T) {
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	valve, _ := fakeValveServer(t, valveOK(steamTestID, false, false))
	srv, cipher := newServerWithSteamVerifier(t, c, valve.URL)
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)

	// Player B claims the Steam identity via native sign-in first.
	resp, body := postSteamAuth(t, srv.URL, "lk", steamTestTicket)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	tok, anonID := anonymousLoginWithID(t, srv.URL, "lk")
	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk", tok,
		map[string]string{"ticket": steamTestTicket})
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))

	var externalID string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT external_id FROM project_players WHERE id = $1`, anonID).Scan(&externalID))
	assert.Contains(t, externalID, "anon_", "a rejected link must keep the old identity")
}

func TestAuthLinkSteam_custom_token_identity_is_never_replaced(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	priv := seedCustomTokenKey(t, c, tenantID)
	valve, _ := fakeValveServer(t, valveOK(steamTestID, false, false))
	srv, cipher := newServerWithSteamVerifier(t, c, valve.URL)
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "lk",
		map[string]string{"token": signCustomToken(t, priv, "dev-keyed-77")})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var session struct {
		AccessToken string `json:"access_token"`
		PlayerID    int64  `json:"player_id"`
	}
	require.NoError(t, json.Unmarshal(body, &session))

	resp, body = authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk",
		session.AccessToken, map[string]string{"ticket": steamTestTicket})
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))

	var externalID string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT external_id FROM project_players WHERE id = $1`, session.PlayerID).Scan(&externalID))
	assert.Equal(t, "dev-keyed-77", externalID,
		"a developer-keyed identity must never be overwritten")
}

func TestAuthLinkSteam_unconfigured_project_is_400(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	valve, calls := fakeValveServer(t, valveOK(steamTestID, false, false))
	srv, _ := newServerWithSteamVerifier(t, c, valve.URL)

	tok, _ := anonymousLoginWithID(t, srv.URL, "lk")
	resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk", tok,
		map[string]string{"ticket": steamTestTicket})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	assert.Zero(t, calls.Load())
}

func TestAuthLinkSteam_repeat_link_same_identity_is_idempotent(t *testing.T) {
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	valve, _ := fakeValveServer(t, valveOK(steamTestID, false, false))
	srv, cipher := newServerWithSteamVerifier(t, c, valve.URL)
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)

	tok, _ := anonymousLoginWithID(t, srv.URL, "lk")
	for i := 0; i < 2; i++ {
		resp, body := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk", tok,
			map[string]string{"ticket": steamTestTicket})
		require.Equal(t, http.StatusNoContent, resp.StatusCode,
			fmt.Sprintf("attempt %d: %s", i+1, string(body)))
	}

	var n int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM project_players WHERE external_id = $1`,
		"steam:"+steamTestID).Scan(&n))
	assert.Equal(t, int64(1), n)
}

// A Steam identity is a way to sign in. A session alone must not add one to a
// player that has an owner.

func setPlayerPassword(t *testing.T, c *cluster, playerID int64, password string) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(context.Background(),
		`UPDATE project_players SET password_hash = $2 WHERE id = $1`, playerID, hash)
	require.NoError(t, err)
}

func playerExternalID(t *testing.T, c *cluster, playerID int64) string {
	t.Helper()
	var externalID string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT external_id FROM project_players WHERE id = $1`, playerID).Scan(&externalID))
	return externalID
}

func TestAuthLinkSteam_should_need_the_password_of_a_player_that_has_one(t *testing.T) {
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	valve, calls := fakeValveServer(t, valveOK(steamTestID, false, false))
	srv, cipher := newServerWithSteamVerifier(t, c, valve.URL)
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)
	tok, id := anonymousLoginWithID(t, srv.URL, "lk")
	setPlayerPassword(t, c, id, "password1")

	var got []int
	for _, body := range []map[string]string{
		{"ticket": steamTestTicket},
		{"ticket": steamTestTicket, "password": "not-the-password"},
	} {
		resp, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk", tok, body)
		got = append(got, resp.StatusCode)
	}
	refusedID, valveCalls := playerExternalID(t, c, id), calls.Load()
	resp, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk", tok,
		map[string]string{"ticket": steamTestTicket, "password": "password1"})
	got = append(got, resp.StatusCode)

	assert.Equal(t, []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNoContent}, got)
	assert.Contains(t, refusedID, "anon_")
	assert.Equal(t, int64(0), valveCalls, "the password is checked before the call to Valve")
	assert.Equal(t, "steam:"+steamTestID, playerExternalID(t, c, id))
}

func TestAuthLinkSteam_should_refuse_a_player_with_an_account_and_no_password(t *testing.T) {
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	valve, _ := fakeValveServer(t, valveOK(steamTestID, false, false))
	srv, cipher := newServerWithSteamVerifier(t, c, valve.URL)
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)
	stolen, id := anonymousLoginWithID(t, srv.URL, "lk")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`WITH a AS (INSERT INTO player_accounts (email, email_verified_at) VALUES ($2, now()) RETURNING id)
		 UPDATE project_players SET player_account_id = a.id, email = $2, email_verified_at = now()
		 FROM a WHERE project_players.id = $1`, id, "invited@example.com")
	require.NoError(t, err)

	resp, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk", stolen,
		map[string]string{"ticket": steamTestTicket, "password": "password1"})

	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, playerExternalID(t, c, id), "anon_")
}

// The check and the write have the call to Valve between them. A password
// that the owner sets in that time must stop the write.
func TestAuthLinkSteam_should_not_link_a_player_that_got_a_password_during_the_call(t *testing.T) {
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	var id int64
	valve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		setPlayerPassword(t, c, id, "password1")
		_, _ = w.Write([]byte(valveOK(steamTestID, false, false)))
	}))
	t.Cleanup(valve.Close)
	srv, cipher := newServerWithSteamVerifier(t, c, valve.URL)
	seedSteamConfig(t, c, cipher, projectID, "480", steamTestKey)
	var tok string
	tok, id = anonymousLoginWithID(t, srv.URL, "lk")

	resp, _ := authedReq(t, http.MethodPost, srv.URL+"/v1/auth/link/steam", "lk", tok,
		map[string]string{"ticket": steamTestTicket})

	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, playerExternalID(t, c, id), "anon_")
}
