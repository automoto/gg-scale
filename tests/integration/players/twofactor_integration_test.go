//go:build integration

package players_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	_ "github.com/automoto/gg-scale/internal/mailer/noop"
	"github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/verifycode"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	tfTestPassword = "player-password-1"

	// testTwoFactorHexKey mirrors internal/players/twofactor_test.go:16, which stays behind as a unit test.
	testTwoFactorHexKey = "6368616e676520746869732070617373776f726420746f206120736563726574"

	accountBasePath          = "/v1/players/account"
	accountSessionCookieName = "ggscale_account_session"
	accountChallengePath     = accountBasePath + "/login/2fa"
	accountTwoFactorPath     = accountBasePath + "/2fa"
	accountTrustCookieName   = "ggscale_account_trust"
	playerTwoFactorIssuer    = "GG Scale"
)

const templateDB = "ggscale_players_template"

var testDBSeq atomic.Uint64

// sharedPostgres starts one migrated Postgres for the package and returns the
// DSN of its template database. The testcontainers reaper removes the container
// when the test process ends.
var sharedPostgres = sync.OnceValues(func() (string, error) {
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx,
		"postgres:17",
		tcpostgres.WithDatabase(templateDB),
		tcpostgres.WithUsername("ggscale"),
		tcpostgres.WithPassword("ggscale"),
		tcpostgres.BasicWaitStrategies(),
		// Each parallel test has its own pools; the default is 100 connections.
		testcontainers.WithCmdArgs("-c", "max_connections=300"),
	)
	if err != nil {
		return "", err
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "", err
	}
	migrationsDir, err := filepath.Abs(filepath.Join("..", "..", "..", "db", "migrations"))
	if err != nil {
		return "", err
	}
	r, err := migrate.New(dsn, migrationsDir)
	if err != nil {
		return "", err
	}
	return dsn, errors.Join(r.Up(), r.Close())
})

func dsnForDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// startPlayersDB gives the test its own copy of the migrated database and marks
// the test as parallel.
func startPlayersDB(t *testing.T) (*db.Pool, *pgxpool.Pool) {
	t.Helper()
	t.Parallel()
	ctx := context.Background()
	templateDSN, err := sharedPostgres()
	require.NoError(t, err)

	admin, err := pgx.Connect(ctx, dsnForDatabase(t, templateDSN, "postgres"))
	require.NoError(t, err)
	defer func() { _ = admin.Close(ctx) }()
	name := fmt.Sprintf("ggscale_players_%d", testDBSeq.Add(1))
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name+" WITH TEMPLATE "+templateDB)
	require.NoError(t, err)

	raw, err := pgxpool.New(ctx, dsnForDatabase(t, templateDSN, name))
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	return db.NewPool(raw), raw
}

// A test server that closes also closes the idle connections of the default
// transport, which the parallel tests share. A request of another test can then
// fail at the moment its response arrives. This type hides the function.
func init() {
	http.DefaultTransport = struct{ http.RoundTripper }{http.DefaultTransport}
}

func newBrowser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func tfPostForm(t *testing.T, c *http.Client, rawURL string, form url.Values) (*http.Response, string) {
	t.Helper()
	resp, err := c.PostForm(rawURL, form)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp, string(body)
}

func jarCookie(t *testing.T, c *http.Client, base, name string) *http.Cookie {
	t.Helper()
	u, err := url.Parse(base + accountBasePath)
	require.NoError(t, err)
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == name {
			return ck
		}
	}
	return nil
}

// primeCSRF GETs the login page so the double-submit cookie lands in the
// jar, then returns its value for the _csrf form field.
func primeCSRF(t *testing.T, c *http.Client, base string) string {
	t.Helper()
	resp, err := c.Get(base + accountBasePath + "/login")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	ck := jarCookie(t, c, base, webutil.CSRFCookieName)
	require.NotNil(t, ck, "login page must mint the csrf cookie")
	return ck.Value
}

func totpNow(t *testing.T, secret string) string {
	t.Helper()
	code, err := totp.GenerateCodeCustom(secret, time.Now(), totp.ValidateOpts{
		Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
	require.NoError(t, err)
	return code
}

func resetAccountTOTPStep(t *testing.T, raw *pgxpool.Pool, email string) {
	t.Helper()
	_, err := raw.Exec(context.Background(),
		`UPDATE player_account_totp SET last_used_step = 0
		 WHERE player_account_id = (SELECT id FROM player_accounts WHERE email = $1)`, email)
	require.NoError(t, err)
}

func createVerifiedAccount(t *testing.T, raw *pgxpool.Pool, email string) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(tfTestPassword), bcrypt.MinCost)
	require.NoError(t, err)
	_, err = raw.Exec(context.Background(),
		`INSERT INTO player_accounts (email, password_hash, email_verified_at)
		 VALUES ($1, $2, now())`, email, hash)
	require.NoError(t, err)
}

func loginForm(email, csrf string) url.Values {
	return url.Values{"email": {email}, "password": {tfTestPassword}, "_csrf": {csrf}}
}

const (
	accountTOTPRows          = `SELECT count(*) FROM player_account_totp t JOIN player_accounts a ON a.id = t.player_account_id WHERE a.email = $1`
	accountTOTPConfirmedRows = accountTOTPRows + ` AND t.confirmed_at IS NOT NULL`
)

// startTwoFactorSetup posts the setup form with the test password and
// returns the secret as the setup page shows it, in groups.
func startTwoFactorSetup(t *testing.T, c *http.Client, base, csrf string) string {
	t.Helper()
	resp, body := tfPostForm(t, c, base+accountTwoFactorPath+"/setup", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	shown := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`).FindStringSubmatch(body)
	require.Len(t, shown, 2, "setup page must show the manual secret")
	return shown[1]
}

func TestPlayerAccountTwoFactor_fullFlow(t *testing.T) {
	pool, raw := startPlayersDB(t)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)

	root := chi.NewRouter()
	root.Mount("/v1/players", players.New(players.Deps{Pool: pool, Mailer: noopMailer, MailFrom: "noreply@test", Config: players.Config{Mount: true}, TwoFactor: cipher, VerifySigningKey: []byte(testEmailVerifySigningKey)}))
	srv := httptest.NewServer(root)
	defer srv.Close()

	createVerifiedAccount(t, raw, "player@example.com")
	loginURL := srv.URL + accountBasePath + "/login"
	challengeURL := srv.URL + accountChallengePath

	// Login without 2FA lands on the account home with a session.
	alice := newBrowser(t)
	csrf := primeCSRF(t, alice, srv.URL)
	resp, _ := tfPostForm(t, alice, loginURL, loginForm("player@example.com", csrf))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, accountBasePath+"/", resp.Header.Get("Location"))
	require.NotNil(t, jarCookie(t, alice, srv.URL, accountSessionCookieName))

	// Enroll via the security pages.
	resp, body := tfPostForm(t, alice, srv.URL+accountTwoFactorPath+"/setup", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	secretMatch := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`).FindStringSubmatch(body)
	require.Len(t, secretMatch, 2, "setup page must show the manual secret")
	secret := strings.ReplaceAll(secretMatch[1], " ", "")

	resp, body = tfPostForm(t, alice, srv.URL+accountTwoFactorPath+"/confirm",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	backupMatches := regexp.MustCompile(`<code>([a-z2-7]{5}-[a-z2-7]{5})</code>`).FindAllStringSubmatch(body, -1)
	require.Len(t, backupMatches, twofactor.BackupCodeCount)
	backupCode := backupMatches[0][1]

	// A fresh browser parks at the challenge with no session.
	bob := newBrowser(t)
	bobCSRF := primeCSRF(t, bob, srv.URL)
	resp, _ = tfPostForm(t, bob, loginURL, loginForm("player@example.com", bobCSRF))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, accountChallengePath, resp.Header.Get("Location"))
	require.Nil(t, jarCookie(t, bob, srv.URL, accountSessionCookieName))

	// The challenge POST is CSRF-protected like every player form.
	resp, _ = tfPostForm(t, bob, challengeURL, url.Values{"code": {"000000"}})
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "missing _csrf must be rejected")

	// Wrong code is rejected; valid code with trust issues session + cookie.
	resp, _ = tfPostForm(t, bob, challengeURL, url.Values{"_csrf": {bobCSRF}, "code": {"000000"}})
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resetAccountTOTPStep(t, raw, "player@example.com")
	resp, _ = tfPostForm(t, bob, challengeURL,
		url.Values{"_csrf": {bobCSRF}, "code": {totpNow(t, secret)}, "trust_device": {"1"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, accountBasePath+"/", resp.Header.Get("Location"))
	require.NotNil(t, jarCookie(t, bob, srv.URL, accountSessionCookieName))
	require.NotNil(t, jarCookie(t, bob, srv.URL, accountTrustCookieName))

	// Trusted device skips the challenge next time.
	resp, _ = tfPostForm(t, bob, loginURL, loginForm("player@example.com", bobCSRF))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, accountBasePath+"/", resp.Header.Get("Location"))

	// A backup code works exactly once.
	carol := newBrowser(t)
	carolCSRF := primeCSRF(t, carol, srv.URL)
	resp, _ = tfPostForm(t, carol, loginURL, loginForm("player@example.com", carolCSRF))
	require.Equal(t, accountChallengePath, resp.Header.Get("Location"))
	resp, _ = tfPostForm(t, carol, challengeURL, url.Values{"_csrf": {carolCSRF}, "code": {backupCode}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.NotNil(t, jarCookie(t, carol, srv.URL, accountSessionCookieName))

	dave := newBrowser(t)
	daveCSRF := primeCSRF(t, dave, srv.URL)
	resp, _ = tfPostForm(t, dave, loginURL, loginForm("player@example.com", daveCSRF))
	require.Equal(t, accountChallengePath, resp.Header.Get("Location"))
	resp, _ = tfPostForm(t, dave, challengeURL, url.Values{"_csrf": {daveCSRF}, "code": {backupCode}})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "spent backup code must not work twice")

	t.Run("verify_path_cannot_bypass_challenge", func(t *testing.T) {
		createVerifiedAccount(t, raw, "unverified@example.com")
		var accountEmail = "unverified@example.com"
		_, err := raw.Exec(context.Background(),
			`UPDATE player_accounts SET email_verified_at = NULL WHERE email = $1`, accountEmail)
		require.NoError(t, err)
		key, err := twofactor.GenerateKey(playerTwoFactorIssuer, accountEmail)
		require.NoError(t, err)
		enc, err := cipher.Encrypt([]byte(key.Secret()))
		require.NoError(t, err)
		_, err = raw.Exec(context.Background(),
			`INSERT INTO player_account_totp (player_account_id, secret_enc, confirmed_at)
			 SELECT id, $1, now() FROM player_accounts WHERE email = $2`, enc, accountEmail)
		require.NoError(t, err)

		erin := newBrowser(t)
		erinCSRF := primeCSRF(t, erin, srv.URL)
		resp, _ := tfPostForm(t, erin, loginURL, loginForm(accountEmail, erinCSRF))
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		require.Equal(t, accountBasePath+"/verify", resp.Header.Get("Location"))

		salt, err := verifycode.NewSalt()
		require.NoError(t, err)
		code, err := verifycode.GenerateCode()
		require.NoError(t, err)
		_, err = raw.Exec(context.Background(),
			`UPDATE player_accounts
			 SET email_verification_code_hash = $1, email_verification_salt = $2,
			     email_verification_expires_at = now() + interval '15 minutes'
			 WHERE email = $3`, verifycode.HashCode([]byte(testEmailVerifySigningKey), salt, code), salt, accountEmail)
		require.NoError(t, err)

		resp, _ = tfPostForm(t, erin, srv.URL+accountBasePath+"/verify",
			url.Values{"_csrf": {erinCSRF}, "code": {code}})
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, accountChallengePath, resp.Header.Get("Location"), "verified 2FA player must land on the challenge, not the account home")
		assert.Nil(t, jarCookie(t, erin, srv.URL, accountSessionCookieName))

		resetAccountTOTPStep(t, raw, accountEmail)
		resp, _ = tfPostForm(t, erin, challengeURL,
			url.Values{"_csrf": {erinCSRF}, "code": {totpNow(t, key.Secret())}})
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, accountBasePath+"/", resp.Header.Get("Location"))
	})

	t.Run("undecryptable_secret_renders_unavailable", func(t *testing.T) {
		createVerifiedAccount(t, raw, "mismatch@example.com")
		foreignCipher, err := twofactor.NewCipher(strings.Repeat("cd", 32))
		require.NoError(t, err)
		key, err := twofactor.GenerateKey(playerTwoFactorIssuer, "mismatch@example.com")
		require.NoError(t, err)
		enc, err := foreignCipher.Encrypt([]byte(key.Secret()))
		require.NoError(t, err)
		_, err = raw.Exec(context.Background(),
			`INSERT INTO player_account_totp (player_account_id, secret_enc, confirmed_at)
			 SELECT id, $1, now() FROM player_accounts WHERE email = 'mismatch@example.com'`, enc)
		require.NoError(t, err)

		ivan := newBrowser(t)
		ivanCSRF := primeCSRF(t, ivan, srv.URL)
		resp, _ := tfPostForm(t, ivan, loginURL, loginForm("mismatch@example.com", ivanCSRF))
		require.Equal(t, accountChallengePath, resp.Header.Get("Location"))
		resp, body := tfPostForm(t, ivan, challengeURL,
			url.Values{"_csrf": {ivanCSRF}, "code": {totpNow(t, key.Secret())}})
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		assert.Contains(t, body, "temporarily unavailable")
		assert.Nil(t, jarCookie(t, ivan, srv.URL, accountSessionCookieName))
	})

	t.Run("disable_restores_plain_login", func(t *testing.T) {
		resetAccountTOTPStep(t, raw, "player@example.com")
		resp, body := tfPostForm(t, carol, srv.URL+accountTwoFactorPath+"/disable", url.Values{
			"_csrf":            {carolCSRF},
			"current_password": {tfTestPassword},
			"code":             {totpNow(t, secret)},
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body, "Two-factor authentication disabled.")

		frank := newBrowser(t)
		frankCSRF := primeCSRF(t, frank, srv.URL)
		resp, _ = tfPostForm(t, frank, loginURL, loginForm("player@example.com", frankCSRF))
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, accountBasePath+"/", resp.Header.Get("Location"))
	})
}

// spentCodeChallenge turns on two-factor sign-in for one account, puts a
// second browser at the challenge, and marks each code of the current window
// as used. It returns that browser, its CSRF token, the challenge URL and the
// secret.
func spentCodeChallenge(t *testing.T) (bob *http.Client, bobCSRF, challengeURL, secret string) {
	t.Helper()
	pool, raw := startPlayersDB(t)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)

	root := chi.NewRouter()
	root.Mount("/v1/players", players.New(players.Deps{Pool: pool, Mailer: noopMailer, MailFrom: "noreply@test", Config: players.Config{Mount: true}, TwoFactor: cipher, VerifySigningKey: []byte(testEmailVerifySigningKey)}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)

	createVerifiedAccount(t, raw, "replay@example.com")
	loginURL := srv.URL + accountBasePath + "/login"
	challengeURL = srv.URL + accountChallengePath

	// Enroll 2FA to obtain the shared secret.
	alice := newBrowser(t)
	csrf := primeCSRF(t, alice, srv.URL)
	resp, _ := tfPostForm(t, alice, loginURL, loginForm("replay@example.com", csrf))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	resp, body := tfPostForm(t, alice, srv.URL+accountTwoFactorPath+"/setup", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	secretMatch := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`).FindStringSubmatch(body)
	require.Len(t, secretMatch, 2)
	secret = strings.ReplaceAll(secretMatch[1], " ", "")
	resp, _ = tfPostForm(t, alice, srv.URL+accountTwoFactorPath+"/confirm",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// A fresh browser parks at the challenge.
	bob = newBrowser(t)
	bobCSRF = primeCSRF(t, bob, srv.URL)
	resp, _ = tfPostForm(t, bob, loginURL, loginForm("replay@example.com", bobCSRF))
	require.Equal(t, accountChallengePath, resp.Header.Get("Location"))

	// Mark every code in the current skew window as already spent, so each
	// submission is a replay the atomic guard rejects (rows == 0).
	_, err = raw.Exec(context.Background(),
		`UPDATE player_account_totp SET last_used_step = $1
		 WHERE player_account_id = (SELECT id FROM player_accounts WHERE email = $2)`,
		time.Now().Unix()/30+10, "replay@example.com")
	require.NoError(t, err)
	return bob, bobCSRF, challengeURL, secret
}

// TestPlayerAccountTwoFactor_replayedValidCodeDoesNotLock guards the fix for
// the valid-code replay bug: resubmitting a cryptographically valid TOTP whose
// timestep is already spent must be rejected as a bad code but must never
// consume a lockout attempt. Only wrong codes count toward the lockout.
func TestPlayerAccountTwoFactor_replayedValidCodeDoesNotLock(t *testing.T) {
	bob, bobCSRF, challengeURL, secret := spentCodeChallenge(t)

	// Replaying the valid-but-spent code well past the lockout cap must keep
	// returning 401 and never 429: a valid code releases its reserved attempt.
	for i := range twofactor.MaxAttempts + 2 {
		resp, _ := tfPostForm(t, bob, challengeURL,
			url.Values{"_csrf": {bobCSRF}, "code": {totpNow(t, secret)}})
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode,
			"replay #%d must be rejected as a bad code, not locked out", i)
	}
}

// A used code gives back only its own attempt. The wrong codes before it stay
// counted, so the fifth wrong code is the last one before the lockout.
func TestPlayerAccountTwoFactor_should_keep_the_count_of_wrong_codes_when_a_used_code_is_sent(t *testing.T) {
	// Arrange
	bob, bobCSRF, challengeURL, secret := spentCodeChallenge(t)
	codes := []string{"000000", "000000", "000000", "000000", totpNow(t, secret), "000000", "000000"}
	want := []int{
		http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized,
		http.StatusUnauthorized, http.StatusUnauthorized, http.StatusTooManyRequests,
	}

	// Act
	got := make([]int, 0, len(codes))
	for _, code := range codes {
		resp, _ := tfPostForm(t, bob, challengeURL, url.Values{"_csrf": {bobCSRF}, "code": {code}})
		got = append(got, resp.StatusCode)
	}

	// Assert
	assert.Equal(t, want, got)
}

func TestPlayerAccountTwoFactor_secret_pages_should_send_no_store(t *testing.T) {
	// Arrange
	pool, raw := startPlayersDB(t)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount("/v1/players", players.New(players.Deps{Pool: pool, Mailer: noopMailer, MailFrom: "noreply@test", Config: players.Config{Mount: true}, TwoFactor: cipher, VerifySigningKey: []byte(testEmailVerifySigningKey)}))
	srv := httptest.NewServer(root)
	defer srv.Close()
	createVerifiedAccount(t, raw, "nostore@example.com")
	c := newBrowser(t)
	csrf := primeCSRF(t, c, srv.URL)
	resp, _ := tfPostForm(t, c, srv.URL+accountBasePath+"/login", loginForm("nostore@example.com", csrf))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	base := srv.URL + accountTwoFactorPath
	got := map[string]string{}
	header := func(name string, resp *http.Response, body string, holds *regexp.Regexp) {
		require.Regexp(t, holds, body, name)
		got[name] = resp.Header.Get("Cache-Control")
	}
	secretRe := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`)
	codesRe := regexp.MustCompile(`<code>[a-z2-7]{5}-[a-z2-7]{5}</code>`)

	// Act
	resp, body := tfPostForm(t, c, base+"/setup", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	header("setup", resp, body, secretRe)
	secret := strings.ReplaceAll(secretRe.FindStringSubmatch(body)[1], " ", "")
	resp, body = tfPostForm(t, c, base+"/confirm", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {"000000"}})
	header("setup after a wrong code", resp, body, secretRe)
	resp, body = tfPostForm(t, c, base+"/confirm", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	header("backup codes after confirm", resp, body, codesRe)
	resetAccountTOTPStep(t, raw, "nostore@example.com")
	resp, body = tfPostForm(t, c, base+"/backup-codes", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	header("regenerated backup codes", resp, body, codesRe)

	// Assert
	assert.Equal(t, map[string]string{
		"setup": "no-store", "setup after a wrong code": "no-store",
		"backup codes after confirm": "no-store", "regenerated backup codes": "no-store",
	}, got)
}

func TestPlayerAccountTwoFactor_setup_needs_the_current_password(t *testing.T) {
	s := startSSOSite(t)
	twoFactorURL := s.url + accountTwoFactorPath
	confirmURL := twoFactorURL + "/confirm"
	const setPasswordFirst = "Set a password first: use the forgot-password page, then come back."
	// ssoSession signs in an account that has no password.
	ssoSession := func(t *testing.T, email, subject string) (*http.Client, string) {
		t.Helper()
		s.createSSOOnlyAccount(t, email, subject)
		s.setGoogleUser(subject, email, true)
		c := newBrowser(t)
		s.signIn(t, c)
		return c, jarCookie(t, c, s.url, webutil.CSRFCookieName).Value
	}

	t.Run("should_refuse_setup", func(t *testing.T) {
		tests := []struct {
			name  string
			email string
			form  url.Values
		}{
			{"without_the_password_field", "setup-no-field@example.com", url.Values{}},
			{"with_a_wrong_password", "setup-wrong@example.com", url.Values{"current_password": {"not-the-password"}}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				createVerifiedAccount(t, s.raw, tt.email)
				c, csrf := s.passwordSession(t, tt.email)
				tt.form.Set("_csrf", csrf)

				resp, body := tfPostForm(t, c, twoFactorURL+"/setup", tt.form)

				assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
				assert.Contains(t, body, "Current password is incorrect")
				assert.NotContains(t, body, "data:image/png")
				assert.Equal(t, 0, s.count(t, accountTOTPRows, tt.email))
			})
		}
	})

	t.Run("should_refuse_an_account_with_no_password", func(t *testing.T) {
		const email = "no-password@example.com"
		c, csrf := ssoSession(t, email, "g-no-password")
		for _, step := range []string{"setup", "confirm"} {
			t.Run("at_"+step, func(t *testing.T) {
				resp, body := tfPostForm(t, c, twoFactorURL+"/"+step, url.Values{"_csrf": {csrf}, "code": {"000000"}})

				assert.Equal(t, http.StatusConflict, resp.StatusCode)
				assert.Contains(t, body, setPasswordFirst)
				assert.Equal(t, 0, s.count(t, accountTOTPRows, email))
			})
		}
	})

	t.Run("should_show_no_setup_form_to_an_account_with_no_password", func(t *testing.T) {
		c, _ := ssoSession(t, "no-password-page@example.com", "g-no-password-page")

		_, page := browserGet(t, c, twoFactorURL)

		assert.Contains(t, page, setPasswordFirst)
		assert.NotContains(t, page, accountTwoFactorPath+"/setup")
	})

	t.Run("should_not_enable_a_pending_secret_of_an_account_with_no_password", func(t *testing.T) {
		const email = "no-password-pending@example.com"
		c, csrf := ssoSession(t, email, "g-no-password-pending")
		secret := s.seedTOTP(t, email, false)

		resp, _ := tfPostForm(t, c, confirmURL, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})

		assert.Equal(t, http.StatusConflict, resp.StatusCode)
		assert.Equal(t, 0, s.count(t, accountTOTPConfirmedRows, email))
	})

	t.Run("should_refuse_confirm_with_a_wrong_password_and_not_show_the_secret", func(t *testing.T) {
		const email = "confirm-wrong@example.com"
		createVerifiedAccount(t, s.raw, email)
		c, csrf := s.passwordSession(t, email)
		shown := startTwoFactorSetup(t, c, s.url, csrf)
		code := totpNow(t, strings.ReplaceAll(shown, " ", ""))

		resp, body := tfPostForm(t, c, confirmURL, url.Values{"_csrf": {csrf}, "current_password": {"not-the-password"}, "code": {code}})

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.Contains(t, body, "Current password is incorrect")
		assert.NotContains(t, body, shown)
		assert.NotContains(t, body, "data:image/png")
		assert.Equal(t, 0, s.count(t, accountTOTPConfirmedRows, email))
	})

	t.Run("should_show_the_secret_again_after_a_wrong_code", func(t *testing.T) {
		const email = "confirm-wrong-code@example.com"
		createVerifiedAccount(t, s.raw, email)
		c, csrf := s.passwordSession(t, email)
		shown := startTwoFactorSetup(t, c, s.url, csrf)

		resp, body := tfPostForm(t, c, confirmURL, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {"000000"}})

		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		assert.Contains(t, body, shown)
		assert.Contains(t, body, `name="current_password"`)
	})

	t.Run("should_enable_two_factor_with_the_password_and_the_code", func(t *testing.T) {
		const email = "confirm-ok@example.com"
		createVerifiedAccount(t, s.raw, email)
		c, csrf := s.passwordSession(t, email)
		shown := startTwoFactorSetup(t, c, s.url, csrf)
		code := totpNow(t, strings.ReplaceAll(shown, " ", ""))

		resp, body := tfPostForm(t, c, confirmURL, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {code}})

		assert.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Equal(t, 1, s.count(t, accountTOTPConfirmedRows, email))
	})
}
