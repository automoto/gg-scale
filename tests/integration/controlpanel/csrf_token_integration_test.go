//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/secretseal"
)

const otherCSRFKey = "fedcba9876543210fedcba9876543210"

// csrfPanel is a control panel host. Two hosts share the database.
func csrfPanel(t *testing.T, pool *db.Pool, key string) string {
	t.Helper()
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer,
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(key),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv.URL
}

// signedIn signs a new user in on base and returns the browser.
func signedIn(t *testing.T, raw *pgxpool.Pool, base, email string) (*http.Client, int64) {
	t.Helper()
	id := createVerifiedUser(t, raw, email)
	c := newBrowser(t)
	resp, _ := tfPostForm(t, c, base+tfLoginPath, loginForm(email))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	return c, id
}

// postWithToken posts a guarded form that fails its own check (no new
// password), so a request that passes the CSRF check gets 422.
func postWithToken(t *testing.T, c *http.Client, base, token string) int {
	t.Helper()
	resp, _ := tfPostForm(t, c, base+accountPagePath, url.Values{"_csrf": {token}, "current_password": {"x"}, "new_password": {""}})
	return resp.StatusCode
}

func TestCSRFToken_should_be_accepted_on_its_own_session(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	c, _ := signedIn(t, raw, base, "own@example.com")
	token := pageCSRF(t, c, base)

	// Act
	status := postWithToken(t, c, base, token)

	// Assert
	assert.Equal(t, http.StatusUnprocessableEntity, status)
}

func TestCSRFToken_should_be_refused_on_another_session(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	a, _ := signedIn(t, raw, base, "a@example.com")
	b, _ := signedIn(t, raw, base, "b@example.com")
	tokenOfA := pageCSRF(t, a, base)

	// Act
	status := postWithToken(t, b, base, tokenOfA)

	// Assert
	assert.Equal(t, http.StatusForbidden, status)
}

func TestCSRFToken_should_be_refused_after_the_session_is_revoked(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	c, id := signedIn(t, raw, base, "revoked@example.com")
	token := pageCSRF(t, c, base)
	_, err := raw.Exec(context.Background(), `UPDATE control_panel_sessions SET revoked_at = now() WHERE control_panel_user_id = $1`, id)
	require.NoError(t, err)

	// Act
	status := postWithToken(t, c, base, token)

	// Assert
	assert.NotContains(t, []int{http.StatusOK, http.StatusUnprocessableEntity}, status)
}

func TestCSRFToken_should_be_refused_after_the_session_expires(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	c, id := signedIn(t, raw, base, "expired@example.com")
	token := pageCSRF(t, c, base)
	_, err := raw.Exec(context.Background(), `UPDATE control_panel_sessions SET expires_at = now() - interval '1 second' WHERE control_panel_user_id = $1`, id)
	require.NoError(t, err)

	// Act
	status := postWithToken(t, c, base, token)

	// Assert
	assert.NotContains(t, []int{http.StatusOK, http.StatusUnprocessableEntity}, status)
}

func TestCSRFToken_should_be_refused_by_a_host_with_another_key(t *testing.T) {
	// Arrange: the same session on a host whose CSRF key changed.
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	changed := csrfPanel(t, pool, otherCSRFKey)
	c, _ := signedIn(t, raw, base, "rekey@example.com")
	token := pageCSRF(t, c, base)
	moveSession(t, c, base, changed)

	// Act
	status := postWithToken(t, c, changed, token)

	// Assert
	assert.Equal(t, http.StatusForbidden, status)
}

func TestCSRFToken_should_be_the_same_on_two_hosts_with_the_same_key(t *testing.T) {
	// Arrange: a second host, or the same host after a restart.
	pool, raw := startTwoFactorDB(t)
	first := csrfPanel(t, pool, testCSRFKey)
	second := csrfPanel(t, pool, testCSRFKey)
	c, _ := signedIn(t, raw, first, "hosts@example.com")
	token := pageCSRF(t, c, first)
	moveSession(t, c, first, second)

	// Act
	status := postWithToken(t, c, second, token)

	// Assert
	assert.Equal(t, []any{token, http.StatusUnprocessableEntity}, []any{pageCSRF(t, c, second), status})
}

func TestCSRFToken_should_stay_valid_after_the_session_is_extended(t *testing.T) {
	// Arrange: the session is near its end, so the next request extends it.
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	c, id := signedIn(t, raw, base, "slide@example.com")
	token := pageCSRF(t, c, base)
	_, err := raw.Exec(context.Background(), `UPDATE control_panel_sessions SET expires_at = now() + interval '1 minute' WHERE control_panel_user_id = $1`, id)
	require.NoError(t, err)
	var before time.Time
	require.NoError(t, raw.QueryRow(context.Background(), `SELECT expires_at FROM control_panel_sessions WHERE control_panel_user_id = $1`, id).Scan(&before))
	pageCSRF(t, c, base)

	// Act
	status := postWithToken(t, c, base, token)

	// Assert
	var after time.Time
	require.NoError(t, raw.QueryRow(context.Background(), `SELECT expires_at FROM control_panel_sessions WHERE control_panel_user_id = $1`, id).Scan(&after))
	assert.Equal(t, []any{true, http.StatusUnprocessableEntity}, []any{after.After(before), status})
}

// storedSecret reads the csrf_secret column that only a host of the previous
// release reads, and the computed token of the same session.
func storedSecret(t *testing.T, raw *pgxpool.Pool, base string, c *http.Client, userID int64) (stored []byte, token string) {
	t.Helper()
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT csrf_secret FROM control_panel_sessions WHERE control_panel_user_id = $1`, userID).Scan(&stored))
	return stored, pageCSRF(t, c, base)
}

// No code of this release reads csrf_secret. A host of the previous release
// that still runs uses it as the token, so each new session must still get
// its own random value, not one that the computed token gives away.
func TestCSRFToken_should_leave_a_random_stored_secret_for_a_new_session(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	a, idA := signedIn(t, raw, base, "stored-a@example.com")
	b, idB := signedIn(t, raw, base, "stored-b@example.com")

	// Act
	storedA, tokenA := storedSecret(t, raw, base, a, idA)
	storedB, _ := storedSecret(t, raw, base, b, idB)

	// Assert
	decodedA, err := base64.RawURLEncoding.DecodeString(tokenA)
	require.NoError(t, err)
	assert.Equal(t,
		[]bool{true, false, false, false},
		[]bool{len(storedA) >= 32, bytes.Equal(storedA, storedB), bytes.Equal(storedA, decodedA), base64.RawURLEncoding.EncodeToString(storedA) == tokenA})
}

// The previous release takes base64url(csrf_secret) as the token and compares
// it with the submitted one. An empty stored value would let a request with
// no token pass on such a host.
func TestCSRFToken_should_never_leave_an_empty_stored_secret(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	signedIn(t, raw, base, "empty-a@example.com")
	signedIn(t, raw, base, "empty-b@example.com")

	// Act
	var emptyRows, rows int
	require.NoError(t, raw.QueryRow(context.Background(), `
		SELECT count(*) FILTER (WHERE csrf_secret IS NULL OR length(csrf_secret) = 0), count(*)
		FROM control_panel_sessions`).Scan(&emptyRows, &rows))

	// Assert
	assert.Equal(t, []int{0, 2}, []int{emptyRows, rows})
}

func TestLoadCSRFKey_should_give_the_same_key_at_each_start_with_and_without_a_root_key(t *testing.T) {
	for _, tc := range []struct {
		name string
		root []byte
	}{
		{"no root key", nil},
		{"root key", []byte("0123456789abcdef0123456789abcdef")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			pool, raw := startTwoFactorDB(t)
			open := func() *secretseal.Store {
				var root *secretseal.Cipher
				if tc.root != nil {
					var err error
					root, err = secretseal.NewCipherKeyring(tc.root)
					require.NoError(t, err)
				}
				s, err := secretseal.OpenStore(context.Background(), pool, root)
				require.NoError(t, err)
				return s
			}
			first, err := controlpanel.LoadCSRFKey(context.Background(), open())
			require.NoError(t, err)

			// Act
			second, err := controlpanel.LoadCSRFKey(context.Background(), open())

			// Assert
			require.NoError(t, err)
			var plainValue []byte
			require.NoError(t, raw.QueryRow(context.Background(),
				`SELECT value FROM server_secrets WHERE name = 'control_panel_csrf_key'`).Scan(&plainValue))
			assert.Equal(t, []any{32, first, tc.root == nil}, []any{len(second), second, plainValue != nil})
		})
	}
}

func TestLoadCSRFKey_should_return_the_key_that_its_row_stores(t *testing.T) {
	for _, tc := range []struct {
		name string
		root []byte
	}{
		{"no root key", nil},
		{"root key", []byte("0123456789abcdef0123456789abcdef")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			pool, raw := startTwoFactorDB(t)
			var root *secretseal.Cipher
			if tc.root != nil {
				var err error
				root, err = secretseal.NewCipherKeyring(tc.root)
				require.NoError(t, err)
			}
			s, err := secretseal.OpenStore(context.Background(), pool, root)
			require.NoError(t, err)

			// Act
			got, err := controlpanel.LoadCSRFKey(context.Background(), s)
			require.NoError(t, err)

			// Assert: the key in the row, opened as the store opens it.
			var value, valueEnc []byte
			require.NoError(t, raw.QueryRow(context.Background(),
				`SELECT value, value_enc FROM server_secrets WHERE name = 'control_panel_csrf_key'`).Scan(&value, &valueEnc))
			stored := value
			if root != nil {
				stored, err = root.DecryptWithAD(valueEnc, secretseal.ServerSecretAD("control_panel_csrf_key"))
				require.NoError(t, err)
			}
			assert.Equal(t, stored, got)
		})
	}
}

// moveSession copies the session cookie of c from one host to another.
func moveSession(t *testing.T, c *http.Client, from, to string) {
	t.Helper()
	cookie := jarCookie(t, c, from, sessionCookieName)
	require.NotNil(t, cookie)
	u, err := url.Parse(to + pathControlPanel)
	require.NoError(t, err)
	c.Jar.SetCookies(u, []*http.Cookie{{Name: cookie.Name, Value: cookie.Value, Path: pathControlPanel}})
}

// The login form has no session, so it is guarded by the origin check of the
// router, which the computed token does not change.
func TestLogin_should_refuse_a_post_from_another_site(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	base := csrfPanel(t, pool, testCSRFKey)
	createVerifiedUser(t, raw, "cross@example.com")
	req, err := http.NewRequest(http.MethodPost, base+tfLoginPath, strings.NewReader(loginForm("cross@example.com").Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")

	// Act
	resp, err := newBrowser(t).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	// Assert
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}
