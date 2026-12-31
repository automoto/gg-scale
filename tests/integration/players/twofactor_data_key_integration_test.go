//go:build integration

package players_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// keyedPlayerSite runs a keyed start (root keys, then the conversion) and
// returns a player site with the two-factor cipher of that start. The first
// root key is SERVER_ENC_KEY, the next one SERVER_ENC_KEY_PREVIOUS.
func keyedPlayerSite(t *testing.T, pool *db.Pool, rootKeys ...[]byte) *httptest.Server {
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
	r.Mount("/v1/players", players.New(players.Deps{Pool: pool, Mailer: noopMailer, MailFrom: "noreply@test", Config: players.Config{Mount: true}, TwoFactor: tf, VerifySigningKey: []byte(testEmailVerifySigningKey)}))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func TestPlayerAccountTwoFactor_should_sign_in_after_the_conversion_and_a_root_key_rotation(t *testing.T) {
	// Arrange: a secret sealed under TWO_FACTOR_ENC_KEY, as the previous
	// release stored it; the conversion under one root key, then deploy 1 of a
	// rotation (new key and previous key) and deploy 2 (new key only).
	pool, raw := startPlayersDB(t)
	createVerifiedAccount(t, raw, "rotated@example.com")
	legacy, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	key, err := twofactor.GenerateKey("GG Scale", "rotated@example.com")
	require.NoError(t, err)
	enc, err := legacy.Encrypt([]byte(key.Secret()))
	require.NoError(t, err)
	_, err = raw.Exec(context.Background(),
		`INSERT INTO player_account_totp (player_account_id, secret_enc, confirmed_at)
		 SELECT id, $2, now() FROM player_accounts WHERE email = $1`, "rotated@example.com", enc)
	require.NoError(t, err)
	oldRoot, newRoot := bytes.Repeat([]byte{0x11}, 32), bytes.Repeat([]byte{0x22}, 32)
	keyedPlayerSite(t, pool, oldRoot)
	keyedPlayerSite(t, pool, newRoot, oldRoot)
	srv := keyedPlayerSite(t, pool, newRoot)
	browser := newBrowser(t)
	csrf := primeCSRF(t, browser, srv.URL)
	resp, _ := tfPostForm(t, browser, srv.URL+accountBasePath+"/login", loginForm("rotated@example.com", csrf))
	require.Equal(t, accountChallengePath, resp.Header.Get("Location"))

	// Act
	resp, _ = tfPostForm(t, browser, srv.URL+accountChallengePath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, key.Secret())}})

	// Assert
	assert.Equal(t, []any{http.StatusSeeOther, accountBasePath + "/"}, []any{resp.StatusCode, resp.Header.Get("Location")})
}
