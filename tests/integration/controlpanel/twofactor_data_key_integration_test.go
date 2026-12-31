//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// keyedTwoFactor runs a keyed start (root key, then the conversion) and
// returns a control panel server with the two-factor cipher of that start.
func keyedTwoFactor(t *testing.T, pool *db.Pool) *httptest.Server {
	t.Helper()
	return keyedTwoFactorWith(t, pool, bytes.Repeat([]byte{0x11}, 32))
}

// keyedTwoFactorWith is keyedTwoFactor with SERVER_ENC_KEY and then
// SERVER_ENC_KEY_PREVIOUS keys.
func keyedTwoFactorWith(t *testing.T, pool *db.Pool, rootKeys ...[]byte) *httptest.Server {
	t.Helper()
	root, err := secretseal.NewCipherKeyring(rootKeys...)
	require.NoError(t, err)
	store, err := secretseal.OpenStore(context.Background(), pool, root)
	require.NoError(t, err)
	tf, _, err := secretconvert.Load(context.Background(), pool, store,
		secretconvert.Settings{TwoFactorEncKey: testTwoFactorHexKey, BatchSize: 50}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	r := chi.NewRouter()
	r.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, TwoFactor: tf, VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey)}))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func TestControlPanelTwoFactor_should_sign_in_with_a_secret_converted_to_the_data_key(t *testing.T) {
	// Arrange: a secret sealed under TWO_FACTOR_ENC_KEY, as the previous
	// release stored it.
	pool, raw := startTwoFactorDB(t)
	userID := createVerifiedUser(t, raw, "legacy@example.com")
	legacy, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	key, err := twofactor.GenerateKey(twoFactorIssuer, "legacy@example.com")
	require.NoError(t, err)
	enc, err := legacy.Encrypt([]byte(key.Secret()))
	require.NoError(t, err)
	_, err = raw.Exec(context.Background(),
		`INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc, confirmed_at) VALUES ($1, $2, now())`, userID, enc)
	require.NoError(t, err)
	srv := keyedTwoFactor(t, pool)
	browser := newBrowser(t)
	resp, _ := tfPostForm(t, browser, srv.URL+tfLoginPath, loginForm("legacy@example.com"))
	require.Equal(t, tfChallenge, resp.Header.Get("Location"))

	// Act
	resp, _ = tfPostForm(t, browser, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, key.Secret())}})

	// Assert
	assert.Equal(t, []any{http.StatusSeeOther, pathControlPanel}, []any{resp.StatusCode, resp.Header.Get("Location")})
}

func TestControlPanelTwoFactor_should_sign_in_after_the_conversion_and_a_root_key_rotation(t *testing.T) {
	// Arrange: the conversion under one root key, then deploy 1 of a rotation
	// (new key and previous key) and deploy 2 (new key only).
	pool, raw := startTwoFactorDB(t)
	userID := createVerifiedUser(t, raw, "rotated@example.com")
	legacy, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	key, err := twofactor.GenerateKey(twoFactorIssuer, "rotated@example.com")
	require.NoError(t, err)
	enc, err := legacy.Encrypt([]byte(key.Secret()))
	require.NoError(t, err)
	_, err = raw.Exec(context.Background(),
		`INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc, confirmed_at) VALUES ($1, $2, now())`, userID, enc)
	require.NoError(t, err)
	oldRoot, newRoot := bytes.Repeat([]byte{0x11}, 32), bytes.Repeat([]byte{0x22}, 32)
	keyedTwoFactorWith(t, pool, oldRoot)
	keyedTwoFactorWith(t, pool, newRoot, oldRoot)
	srv := keyedTwoFactorWith(t, pool, newRoot)
	browser := newBrowser(t)
	resp, _ := tfPostForm(t, browser, srv.URL+tfLoginPath, loginForm("rotated@example.com"))
	require.Equal(t, tfChallenge, resp.Header.Get("Location"))

	// Act
	resp, _ = tfPostForm(t, browser, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, key.Secret())}})

	// Assert
	assert.Equal(t, []any{http.StatusSeeOther, pathControlPanel}, []any{resp.StatusCode, resp.Header.Get("Location")})
}

func TestControlPanelTwoFactor_should_store_a_new_enrolment_in_the_data_format(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	userID := createVerifiedUser(t, raw, "new@example.com")
	srv := keyedTwoFactor(t, pool)
	browser := newBrowser(t)
	resp, _ := tfPostForm(t, browser, srv.URL+tfLoginPath, loginForm("new@example.com"))
	require.Equal(t, pathControlPanel, resp.Header.Get("Location"))
	csrf := latestCSRF(t, raw, userID)
	resp, body := tfPostForm(t, browser, srv.URL+"/v1/control-panel/account/2fa/setup", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	match := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`).FindStringSubmatch(body)
	require.Len(t, match, 2)
	secret := strings.ReplaceAll(match[1], " ", "")

	// Act
	resp, _ = tfPostForm(t, browser, srv.URL+"/v1/control-panel/account/2fa/confirm",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})

	// Assert
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var stored []byte
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT secret_enc FROM control_panel_user_totp WHERE control_panel_user_id = $1`, userID).Scan(&stored))
	assert.True(t, secretseal.IsDataFrame(stored))
}
