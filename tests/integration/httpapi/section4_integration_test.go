//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/storagelimit"
	"github.com/automoto/gg-scale/internal/tenant"
)

func newFullStackServer(t *testing.T, c *cluster) (*httptest.Server, *mailer.Recorder) {
	return newFullStackServerWithStorageMax(t, c, 0)
}

func newFullStackServerWithStorageMax(t *testing.T, c *cluster, storageMaxValueBytes int64) (*httptest.Server, *mailer.Recorder) {
	return newFullStackServerWith(t, c, func(d *httpapi.Deps) { d.StorageMaxValueBytes = storageMaxValueBytes })
}

// newFullStackServerWith starts the full server after set changed its Deps.
func newFullStackServerWith(t *testing.T, c *cluster, set func(*httpapi.Deps)) (*httptest.Server, *mailer.Recorder) {
	t.Helper()
	// Surface server-side errors in test output.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))

	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	rec := &mailer.Recorder{}
	pool := db.NewPool(c.appPool)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)

	deps := httpapi.Deps{
		Version: "v1", Commit: "test",
		Pool:          pool,
		Lookup:        tenant.NewSQLLookup(c.appPool),
		Limiter:       ratelimit.NewCacheLimiter(c.cache),
		Signer:        signer,
		Mailer:        rec,
		Cache:         c.cache,
		RBAC:          authorizer,
		StorageLimits: storagelimit.NewStore(pool),
	}
	set(&deps)
	srv := httptest.NewServer(httpapi.NewRouter(deps))
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestStorage_value_size_overrides_work_above_huma_default(t *testing.T) {
	c := startCluster(t)
	overriddenTenantID, overriddenProjectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-large-override")
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-default-limit")
	store := storagelimit.NewStore(db.NewPool(c.appPool))
	const overrideBytes = 2097152
	require.NoError(t, store.Set(context.Background(), 0, overriddenTenantID, nil, overrideBytes))
	require.NoError(t, store.Set(context.Background(), 0, overriddenTenantID, &overriddenProjectID, overrideBytes))

	overrideServer, _ := newFullStackServerWithStorageMax(t, c, overrideBytes)
	defaultServer, _ := newFullStackServer(t, c)
	overrideAccess := anonymousLogin(t, overrideServer.URL, "storage-large-override")
	defaultAccess := anonymousLogin(t, defaultServer.URL, "storage-default-limit")
	allowedBody := map[string]string{"blob": strings.Repeat("a", 1572864)}
	overrideTarget := overrideServer.URL + "/v1/storage/objects/large"

	resp, body := authedReq(t, http.MethodPut, overrideTarget,
		"storage-large-override", overrideAccess, allowedBody)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	resp, body = authedReq(t, http.MethodGet, overrideTarget,
		"storage-large-override", overrideAccess, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	exactLimitValue := []byte(`"` + strings.Repeat("a", overrideBytes-2) + `"`)
	exactLimit := storageRequestStatus(http.MethodPut,
		overrideServer.URL+"/v1/storage/objects/exact-limit",
		"storage-large-override", overrideAccess, exactLimitValue, "")
	require.NoError(t, exactLimit.err)
	require.Equal(t, http.StatusOK, exactLimit.status, exactLimit.body)

	resp, body = authedReq(t, http.MethodPut,
		overrideServer.URL+"/v1/storage/objects/over-override",
		"storage-large-override", overrideAccess,
		map[string]string{"blob": strings.Repeat("a", overrideBytes)})
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, string(body))

	resp, body = authedReq(t, http.MethodPut,
		defaultServer.URL+"/v1/storage/objects/no-override",
		"storage-default-limit", defaultAccess, allowedBody)
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, string(body))

	frameworkRejected := storageRequestStatus(http.MethodPut,
		defaultServer.URL+"/v1/storage/objects/framework-limit",
		"storage-default-limit", defaultAccess,
		[]byte(strings.Repeat("x", 1572864)), "")
	require.NoError(t, frameworkRejected.err)
	require.Equal(t, http.StatusRequestEntityTooLarge, frameworkRejected.status, frameworkRejected.body)

	resp, body = authedReq(t, http.MethodDelete, overrideTarget,
		"storage-large-override", overrideAccess, nil)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
}

func doJSON(t *testing.T, method, url, bearer string, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, url, rdr)
	require.NoError(t, err)
	if rdr != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, raw
}

func authedReq(t *testing.T, method, url, bearer, sessionToken string, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, url, rdr)
	require.NoError(t, err)
	if rdr != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("X-Session-Token", sessionToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, raw
}

func anonymousLogin(t *testing.T, baseURL, apiKey string) string {
	tok, _ := anonymousLoginWithID(t, baseURL, apiKey)
	return tok
}

func anonymousLoginWithID(t *testing.T, baseURL, apiKey string) (string, int64) {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, baseURL+"/v1/auth/anonymous", apiKey, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out struct {
		AccessToken string `json:"access_token"`
		PlayerID    int64  `json:"player_id"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	return out.AccessToken, out.PlayerID
}

func extractVerifyToken(t *testing.T, body string) string {
	t.Helper()
	const marker = "code is "
	i := strings.Index(body, marker)
	require.GreaterOrEqual(t, i, 0, "verify body shape changed: %q", body)
	rest := body[i+len(marker):]
	end := strings.IndexAny(rest, " \n")
	require.Greater(t, end, 0)
	return rest[:end]
}

// -------- Auth flow --------

func TestSignup_then_verify_then_login_then_refresh_then_logout(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newFullStackServer(t, c)

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "k",
		map[string]string{"email": "alice@example.com", "password": "supersecret"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Len(t, rec.Sent, 1)
	verifyToken := extractVerifyToken(t, rec.Sent[0].Body)

	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "k",
		map[string]string{"email": "alice@example.com", "code": verifyToken, "password": "supersecret"})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "k",
		map[string]string{"email": "alice@example.com", "password": "supersecret"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var session struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		PlayerID     int64  `json:"player_id"`
	}
	require.NoError(t, json.Unmarshal(body, &session))
	require.NotEmpty(t, session.AccessToken)

	resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/refresh", "k",
		map[string]string{"refresh_token": session.RefreshToken})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	require.NoError(t, json.Unmarshal(body, &refreshed))
	assert.NotEqual(t, session.RefreshToken, refreshed.RefreshToken)

	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/refresh", "k",
		map[string]string{"refresh_token": session.RefreshToken})
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/logout", "k",
		map[string]string{"refresh_token": refreshed.RefreshToken})
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestLogin_before_verification_is_denied(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "k",
		map[string]string{"email": "unverified@example.com", "password": "supersecret"})
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	// No verify step: signup made no player, so login gets the same answer as
	// for an unknown address.
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "k",
		map[string]string{"email": "unverified@example.com", "password": "supersecret"})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))
}

func TestSignup_responds_uniformly_on_duplicate(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)

	_, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "k",
		map[string]string{"email": "dup@example.com", "password": "supersecret"})
	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "k",
		map[string]string{"email": "dup@example.com", "password": "supersecret"})

	// Uniform 202 on both insert and conflict — the previous 409 leaked
	// account existence to unauthenticated callers (user-enumeration oracle).
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
}

func TestLogin_with_wrong_password_returns_401(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newFullStackServer(t, c)

	_, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/signup", "k",
		map[string]string{"email": "bob@example.com", "password": "rightpass1"})
	verifyToken := extractVerifyToken(t, rec.Sent[0].Body)
	_, _ = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/verify", "k",
		map[string]string{"email": "bob@example.com", "code": verifyToken, "password": "rightpass1"})

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "k",
		map[string]string{"email": "bob@example.com", "password": "wrongpass"})

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestLogin_with_nonexistent_email_returns_401_with_bcrypt_timing(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)

	start := time.Now()
	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "k",
		map[string]string{"email": "ghost@example.com", "password": "anything"})
	elapsed := time.Since(start)

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Greater(t, elapsed, 100*time.Millisecond,
		"login on missing email must run a dummy bcrypt to prevent enumeration")
}

// seedPlayerWithNoPassword makes a player that has a proven email and no
// password, as an invite from the studio does.
func seedPlayerWithNoPassword(t *testing.T, c *cluster, srvURL, apiKey, email string) {
	t.Helper()
	_, id := anonymousLoginWithID(t, srvURL, apiKey)
	setPlayerEmail(t, c, id, email)
}

// A player with no password must cost one password compare, as an unknown
// address does. An answer that comes at once shows that the address is a
// player of the game. The test compares the two times: a fixed limit does
// not show the difference when the machine is busy.
func TestLogin_should_take_as_long_for_a_player_with_no_password_as_for_an_unknown_address(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newEmailServer(t, c)
	seedPlayerWithNoPassword(t, c, srv.URL, "k", "no-password@example.com")
	loginTime := func(email string) time.Duration {
		start := time.Now()
		resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "k",
			map[string]string{"email": email, "password": "anything"})
		elapsed := time.Since(start)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		return elapsed
	}

	// The shortest of some tries, in turns: a busy machine makes a try
	// longer, not shorter.
	unknown, noPassword := time.Hour, time.Hour
	for range 5 {
		unknown = min(unknown, loginTime("unknown@example.com"))
		noPassword = min(noPassword, loginTime("no-password@example.com"))
	}

	assert.Greater(t, noPassword, unknown/4)
}

// The answer of a refused login does not show what the address is.
func TestLogin_should_give_the_same_answer_for_each_refused_address(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, rec := newFullStackServer(t, c)
	signupVerifiedPlayer(t, srv.URL, "k", rec, "other-password@example.com", "the-right-password")
	seedPlayerWithNoPassword(t, c, srv.URL, "k", "no-password@example.com")
	answer := func(email string) string {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", "k",
			map[string]string{"email": email, "password": "not-the-password"})
		return fmt.Sprintf("%d %s", resp.StatusCode, body)
	}

	unknown := answer("unknown@example.com")

	assert.Contains(t, unknown, "401 ")
	assert.Equal(t, []string{unknown, unknown},
		[]string{answer("no-password@example.com"), answer("other-password@example.com")})
}

func TestCustomToken_mints_session_for_external_user(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	priv := seedCustomTokenKey(t, c, tenantID)

	srv, _ := newFullStackServer(t, c)
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "k",
		map[string]string{"token": signCustomToken(t, priv, "steam_99")})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	var session struct {
		PlayerID int64 `json:"player_id"`
	}
	require.NoError(t, json.Unmarshal(body, &session))
	assert.Greater(t, session.PlayerID, int64(0))

	var got string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT external_id FROM project_players WHERE id = $1 AND project_id = $2`,
		session.PlayerID, projectID).Scan(&got))
	assert.Equal(t, "steam_99", got)
}

// TestCustomToken_hs256_tokens_are_rejected pins the breaking change: the
// verifier accepts only the algorithm matching the stored public key, so a
// legacy HS256 token (or any alg-confusion attempt) fails closed.
func TestCustomToken_hs256_tokens_are_rejected(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	seedCustomTokenKey(t, c, tenantID)

	srv, _ := newFullStackServer(t, c)
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"external_id": "steam_99",
		"exp":         time.Now().Add(time.Hour).Unix(),
		"aud":         "ggscale-custom-token",
	})
	signed, err := tok.SignedString([]byte("legacy-shared-secret"))
	require.NoError(t, err)

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "k",
		map[string]string{"token": signed})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))
}

func TestCustomToken_wrong_key_is_rejected(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	seedCustomTokenKey(t, c, tenantID)
	_, otherPriv, err := ed25519.GenerateKey(cryptorand.Reader)
	require.NoError(t, err)

	srv, _ := newFullStackServer(t, c)
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "k",
		map[string]string{"token": signCustomToken(t, otherPriv, "steam_99")})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))
}

func TestCustomToken_unconfigured_tenant_is_400(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	_, priv, err := ed25519.GenerateKey(cryptorand.Reader)
	require.NoError(t, err)

	srv, _ := newFullStackServer(t, c)
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "k",
		map[string]string{"token": signCustomToken(t, priv, "steam_99")})
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "not configured")
}

// -------- Storage --------

func TestStorage_put_get_delete_round_trip(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)
	access := anonymousLogin(t, srv.URL, "k")

	resp, body := authedReq(t, http.MethodPut, srv.URL+"/v1/storage/objects/save", "k", access,
		map[string]any{"hp": 100})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var put struct {
		Version int64 `json:"version"`
	}
	require.NoError(t, json.Unmarshal(body, &put))
	assert.Equal(t, int64(1), put.Version)

	resp, body = authedReq(t, http.MethodGet, srv.URL+"/v1/storage/objects/save", "k", access, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got struct {
		Value   json.RawMessage `json:"value"`
		Version int64           `json:"version"`
	}
	require.NoError(t, json.Unmarshal(body, &got))
	assert.JSONEq(t, `{"hp":100}`, string(got.Value))
	assert.Equal(t, int64(1), got.Version)

	resp, body = authedReq(t, http.MethodPut, srv.URL+"/v1/storage/objects/save", "k", access,
		map[string]any{"hp": 50})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal(body, &put))
	assert.Equal(t, int64(2), put.Version)

	resp, _ = authedReq(t, http.MethodDelete, srv.URL+"/v1/storage/objects/save", "k", access, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	resp, _ = authedReq(t, http.MethodGet, srv.URL+"/v1/storage/objects/save", "k", access, nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestStorage_list_returns_metadata_without_values(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-list-metadata")
	srv, _ := newFullStackServer(t, c)
	access := anonymousLogin(t, srv.URL, "storage-list-metadata")

	resp, body := authedReq(t, http.MethodPut,
		srv.URL+"/v1/storage/objects/metadata", "storage-list-metadata", access,
		map[string]any{"hp": 100})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	resp, body = authedReq(t, http.MethodGet,
		srv.URL+"/v1/storage/objects?key_prefix=metadata", "storage-list-metadata", access, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var listed struct {
		Items []struct {
			Key       string          `json:"key"`
			Value     json.RawMessage `json:"value"`
			Version   int64           `json:"version"`
			UpdatedAt string          `json:"updated_at"`
			SizeBytes int64           `json:"size_bytes"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(body, &listed))
	require.Len(t, listed.Items, 1)
	assert.Equal(t, "metadata", listed.Items[0].Key)
	assert.Empty(t, listed.Items[0].Value)
	assert.Equal(t, int64(1), listed.Items[0].Version)
	assert.NotEmpty(t, listed.Items[0].UpdatedAt)
	assert.Equal(t, int64(len(`{"hp": 100}`)), listed.Items[0].SizeBytes)
}

func TestStorage_list_treats_key_prefix_wildcards_as_literals(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-list-prefix")
	srv, _ := newFullStackServer(t, c)
	access := anonymousLogin(t, srv.URL, "storage-list-prefix")

	for _, key := range []string{
		"percent%match", "percentXmatch", "under_match", "underXmatch", `slash\match`,
	} {
		resp, body := authedReq(t, http.MethodPut,
			srv.URL+"/v1/storage/objects/"+url.PathEscape(key), "storage-list-prefix", access,
			map[string]string{"key": key})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}

	tests := []struct {
		name      string
		prefix    string
		wantedKey string
	}{
		{name: "percent", prefix: "percent%", wantedKey: "percent%match"},
		{name: "underscore", prefix: "under_", wantedKey: "under_match"},
		{name: "backslash", prefix: `slash\`, wantedKey: `slash\match`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			query := url.Values{"key_prefix": []string{tc.prefix}}.Encode()
			resp, body := authedReq(t, http.MethodGet,
				srv.URL+"/v1/storage/objects?"+query, "storage-list-prefix", access, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var listed struct {
				Items []struct {
					Key string `json:"key"`
				} `json:"items"`
			}
			require.NoError(t, json.Unmarshal(body, &listed))
			require.Len(t, listed.Items, 1)
			assert.Equal(t, tc.wantedKey, listed.Items[0].Key)
		})
	}
}

func TestStorage_list_preserves_cursor_pagination(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "storage-list-pagination")
	srv, _ := newFullStackServer(t, c)
	access := anonymousLogin(t, srv.URL, "storage-list-pagination")

	for _, key := range []string{"page-a", "page-b", "page-c"} {
		resp, body := authedReq(t, http.MethodPut,
			srv.URL+"/v1/storage/objects/"+key, "storage-list-pagination", access,
			map[string]string{"key": key})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}

	type page struct {
		Items []struct {
			Key string `json:"key"`
		} `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	resp, body := authedReq(t, http.MethodGet,
		srv.URL+"/v1/storage/objects?key_prefix=page-&limit=2", "storage-list-pagination", access, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var first page
	require.NoError(t, json.Unmarshal(body, &first))
	require.Len(t, first.Items, 2)
	assert.Equal(t, []string{"page-a", "page-b"}, []string{first.Items[0].Key, first.Items[1].Key})
	require.NotEmpty(t, first.NextCursor)

	query := url.Values{
		"key_prefix": []string{"page-"},
		"limit":      []string{"2"},
		"cursor":     []string{first.NextCursor},
	}.Encode()
	resp, body = authedReq(t, http.MethodGet,
		srv.URL+"/v1/storage/objects?"+query, "storage-list-pagination", access, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var second page
	require.NoError(t, json.Unmarshal(body, &second))
	require.Len(t, second.Items, 1)
	assert.Equal(t, "page-c", second.Items[0].Key)
	assert.Empty(t, second.NextCursor)
}

func TestStorageLimit_resolution_precedence(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	store := storagelimit.NewStore(db.NewPool(c.appPool))
	ctx := context.Background()

	// No overrides → the caller's platform default.
	got, err := store.Resolve(ctx, tenantID, projectID, 999)
	require.NoError(t, err)
	assert.Equal(t, int64(999), got)

	// Tenant override applies.
	require.NoError(t, store.Set(ctx, 0, tenantID, nil, 5000))
	got, err = store.Resolve(ctx, tenantID, projectID, 999)
	require.NoError(t, err)
	assert.Equal(t, int64(5000), got)

	// Project override wins over the tenant override.
	pid := projectID
	require.NoError(t, store.Set(ctx, 0, tenantID, &pid, 2000))
	got, err = store.Resolve(ctx, tenantID, projectID, 999)
	require.NoError(t, err)
	assert.Equal(t, int64(2000), got)

	// Clearing the project override falls back to the tenant override.
	require.NoError(t, store.Set(ctx, 0, tenantID, &pid, 0))
	got, err = store.Resolve(ctx, tenantID, projectID, 999)
	require.NoError(t, err)
	assert.Equal(t, int64(5000), got)

	// Set a project override at the tenant ceiling, then lower the tenant
	// override below it: the stale project value is clamped to the new ceiling
	// instead of outliving it.
	require.NoError(t, store.Set(ctx, 0, tenantID, &pid, 5000))
	require.NoError(t, store.Set(ctx, 0, tenantID, nil, 3000))
	got, err = store.Resolve(ctx, tenantID, projectID, 999)
	require.NoError(t, err)
	assert.Equal(t, int64(3000), got)

	// Clearing the tenant override drops the ceiling to the platform default,
	// which also clamps the still-present project override.
	require.NoError(t, store.Set(ctx, 0, tenantID, nil, 0))
	got, err = store.Resolve(ctx, tenantID, projectID, 999)
	require.NoError(t, err)
	assert.Equal(t, int64(999), got)

	// Re-setting the same project row updates in place (ON CONFLICT upsert)
	// rather than erroring on the unique index.
	require.NoError(t, store.Set(ctx, 0, tenantID, &pid, 400))
	got, err = store.Resolve(ctx, tenantID, projectID, 999)
	require.NoError(t, err)
	assert.Equal(t, int64(400), got)
}

func TestStorage_respects_tenant_limit_override(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	// A 1 KiB tenant-level override, so the test needn't send a 1 MiB payload to
	// exceed the platform default — and it exercises the override resolution.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO storage_limits (tenant_id, max_value_bytes) VALUES ($1, 1024)`, tenantID)
	require.NoError(t, err)

	srv, _ := newFullStackServer(t, c)
	access := anonymousLogin(t, srv.URL, "k")

	// Over the 1 KiB cap → 413, before any DB write.
	resp, body := authedReq(t, http.MethodPut, srv.URL+"/v1/storage/objects/big", "k", access,
		map[string]any{"blob": strings.Repeat("a", 2000)})
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, string(body))
	resp, _ = authedReq(t, http.MethodGet, srv.URL+"/v1/storage/objects/big", "k", access, nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Under the cap → stored.
	resp, body = authedReq(t, http.MethodPut, srv.URL+"/v1/storage/objects/small", "k", access,
		map[string]any{"hp": 100})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
}

func TestStorage_if_match_blocks_stale_writes(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)
	access := anonymousLogin(t, srv.URL, "k")

	resp, _ := authedReq(t, http.MethodPut, srv.URL+"/v1/storage/objects/x", "k", access,
		map[string]any{"v": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/storage/objects/x",
		bytes.NewReader([]byte(`{"v":2}`)))
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set("X-Session-Token", access)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", "0")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusPreconditionFailed, resp.StatusCode)
}

// -------- Leaderboards --------

func TestLeaderboard_submit_then_top_returns_best_score_per_user(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)

	var leaderboardID int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`INSERT INTO leaderboards (tenant_id, project_id, name) VALUES ($1, $2, 'main') RETURNING id`,
		tenantID, projectID).Scan(&leaderboardID))

	a := anonymousLogin(t, srv.URL, "k")
	b := anonymousLogin(t, srv.URL, "k")

	for _, sc := range []struct {
		token string
		score int64
	}{{a, 100}, {a, 50}, {b, 75}} {
		resp, _ := authedReq(t, http.MethodPost,
			fmt.Sprintf("%s/v1/leaderboards/%d/scores", srv.URL, leaderboardID),
			"k", sc.token, map[string]int64{"score": sc.score})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
	}

	resp, body := authedReq(t, http.MethodGet,
		fmt.Sprintf("%s/v1/leaderboards/%d/top?limit=10", srv.URL, leaderboardID),
		"k", a, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var top struct {
		Entries []struct {
			Score int64 `json:"score"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(body, &top))
	require.Len(t, top.Entries, 2)
	assert.Equal(t, int64(100), top.Entries[0].Score)
	assert.Equal(t, int64(75), top.Entries[1].Score)
}

func TestLeaderboard_ascendingSortUsesLowestScorePerUser(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)

	var leaderboardID int64
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`INSERT INTO leaderboards (tenant_id, project_id, name, sort_order) VALUES ($1, $2, 'time-trial', 'asc') RETURNING id`,
		tenantID, projectID).Scan(&leaderboardID))

	a := anonymousLogin(t, srv.URL, "k")
	b := anonymousLogin(t, srv.URL, "k")

	for _, sc := range []struct {
		token string
		score int64
	}{{a, 100}, {a, 50}, {b, 75}} {
		resp, _ := authedReq(t, http.MethodPost,
			fmt.Sprintf("%s/v1/leaderboards/%d/scores", srv.URL, leaderboardID),
			"k", sc.token, map[string]int64{"score": sc.score})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
	}

	resp, body := authedReq(t, http.MethodGet,
		fmt.Sprintf("%s/v1/leaderboards/%d/top?limit=10", srv.URL, leaderboardID),
		"k", a, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var top struct {
		Entries []struct {
			Score int64 `json:"score"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(body, &top))
	require.Len(t, top.Entries, 2)
	assert.Equal(t, int64(50), top.Entries[0].Score)
	assert.Equal(t, int64(75), top.Entries[1].Score)
}

// -------- Friends --------

func TestFriends_request_accept_list(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)

	tokA, idA := anonymousLoginWithID(t, srv.URL, "k")
	tokB, idB := anonymousLoginWithID(t, srv.URL, "k")
	linkPlayerAccount(t, c, idA)
	linkPlayerAccount(t, c, idB)

	resp, _ := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/friends/%d/request", srv.URL, idB), "k", tokA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp, _ = authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/friends/%d/accept", srv.URL, idA), "k", tokB, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp, body := authedReq(t, http.MethodGet,
		srv.URL+"/v1/friends/?status=accepted", "k", tokB, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var list struct {
		Items []struct {
			Status string `json:"status"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(body, &list))
	require.Len(t, list.Items, 1)
	assert.Equal(t, "accepted", list.Items[0].Status)
}

func TestFriends_re_request_after_rejection_transitions_to_pending(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)

	tokA, idA := anonymousLoginWithID(t, srv.URL, "k")
	tokB, idB := anonymousLoginWithID(t, srv.URL, "k")
	linkPlayerAccount(t, c, idA)
	linkPlayerAccount(t, c, idB)

	_, _ = authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/friends/%d/request", srv.URL, idB), "k", tokA, nil)
	_, _ = authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/friends/%d/reject", srv.URL, idA), "k", tokB, nil)

	resp, body := authedReq(t, http.MethodPost,
		fmt.Sprintf("%s/v1/friends/%d/request", srv.URL, idB), "k", tokA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var got struct {
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, "pending", got.Status)
}

// -------- Profile --------

func TestProfile_get_returns_calling_user(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv, _ := newFullStackServer(t, c)

	tok, id := anonymousLoginWithID(t, srv.URL, "k")

	resp, body := authedReq(t, http.MethodGet, srv.URL+"/v1/profile/", "k", tok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var got struct {
		ID         int64  `json:"id"`
		ExternalID string `json:"external_id"`
	}
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, id, got.ID)
}
