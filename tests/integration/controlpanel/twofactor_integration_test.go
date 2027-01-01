//go:build integration

// e2e:bucket a

package controlpanel_test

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
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	_ "github.com/automoto/gg-scale/internal/mailer/noop"
	"github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/verifycode"
)

const (
	tfTestPassword = "correct-horse-battery"
	tfLoginPath    = "/v1/control-panel/login"
	tfChallenge    = "/v1/control-panel/login/2fa"

	// testTwoFactorHexKey mirrors internal/controlpanel/twofactor_test.go:15, which stays behind as a unit test.
	testTwoFactorHexKey = "6368616e676520746869732070617373776f726420746f206120736563726574"

	pathControlPanel        = "/v1/control-panel"
	sessionCookieName       = "ggscale_control_panel_session"
	trustedDeviceCookieName = "ggscale_control_panel_trust"
	pathControlPanelAccount = "/v1/control-panel/account/password"
	twoFactorIssuer         = "GG Scale control panel"
)

const templateDB = "ggscale_controlpanel_template"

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

// startTwoFactorDB gives the test its own copy of the migrated database and
// marks the test as parallel.
func startTwoFactorDB(t *testing.T) (*db.Pool, *pgxpool.Pool) {
	t.Helper()
	t.Parallel()
	return startSerialDB(t)
}

// startSerialDB gives the test its own copy of the migrated database and
// leaves the test serial: it runs before the parallel tests of the package,
// and no other test runs at the same time.
func startSerialDB(t *testing.T) (*db.Pool, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	templateDSN, err := sharedPostgres()
	require.NoError(t, err)

	admin, err := pgx.Connect(ctx, dsnForDatabase(t, templateDSN, "postgres"))
	require.NoError(t, err)
	defer func() { _ = admin.Close(ctx) }()
	name := fmt.Sprintf("ggscale_controlpanel_%d", testDBSeq.Add(1))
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

// newBrowser is an http.Client with a cookie jar that surfaces redirects
// instead of following them, so tests can assert on 303 targets.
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
	u, err := url.Parse(base + pathControlPanel)
	require.NoError(t, err)
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == name {
			return ck
		}
	}
	return nil
}

func totpNow(t *testing.T, secret string) string {
	t.Helper()
	code, err := totp.GenerateCodeCustom(secret, time.Now(), totp.ValidateOpts{
		Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
	require.NoError(t, err)
	return code
}

// resetTOTPStep simulates the passage of a TOTP period so consecutive
// logins in the same test second don't trip the replay guard.
func resetTOTPStep(t *testing.T, raw *pgxpool.Pool, userID int64) {
	t.Helper()
	_, err := raw.Exec(context.Background(),
		`UPDATE control_panel_user_totp SET last_used_step = 0 WHERE control_panel_user_id = $1`, userID)
	require.NoError(t, err)
}

// latestCSRF computes the CSRF token of the newest live session of the user,
// as a host with testCSRFKey does.
func latestCSRF(t *testing.T, raw *pgxpool.Pool, userID int64) string {
	t.Helper()
	var id int64
	var createdAt time.Time
	var refreshHash []byte
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT id, created_at, refresh_hash FROM control_panel_sessions
		 WHERE control_panel_user_id = $1 AND revoked_at IS NULL
		 ORDER BY id DESC LIMIT 1`, userID).Scan(&id, &createdAt, &refreshHash))
	return controlpanel.CSRFToken([]byte(testCSRFKey), id, createdAt, refreshHash)
}

func createVerifiedUser(t *testing.T, raw *pgxpool.Pool, email string) int64 {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(tfTestPassword), bcrypt.MinCost)
	require.NoError(t, err)
	var id int64
	require.NoError(t, raw.QueryRow(context.Background(),
		`INSERT INTO control_panel_users (email, password_hash, email_verified_at)
		 VALUES ($1, $2, now()) RETURNING id`, email, hash).Scan(&id))
	return id
}

func loginForm(email string) url.Values {
	return url.Values{"email": {email}, "password": {tfTestPassword}}
}

func TestControlPanelTwoFactor_fullFlow(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)

	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, TwoFactor: cipher, VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey)}))
	srv := httptest.NewServer(root)
	defer srv.Close()

	userID := createVerifiedUser(t, raw, "op@example.com")
	alice := newBrowser(t)

	// Without 2FA the login lands straight on the control panel with a session.
	resp, _ := tfPostForm(t, alice, srv.URL+tfLoginPath, loginForm("op@example.com"))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, pathControlPanel, resp.Header.Get("Location"))
	require.NotNil(t, jarCookie(t, alice, srv.URL, sessionCookieName))

	// Enroll: setup page carries the manual-entry secret, confirm returns
	// the one-time backup codes.
	csrf := latestCSRF(t, raw, userID)
	resp, body := tfPostForm(t, alice, srv.URL+"/v1/control-panel/account/2fa/setup", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	secretMatch := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`).FindStringSubmatch(body)
	require.Len(t, secretMatch, 2, "setup page must show the manual secret")
	secret := strings.ReplaceAll(secretMatch[1], " ", "")

	resp, body = tfPostForm(t, alice, srv.URL+"/v1/control-panel/account/2fa/confirm",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	backupMatches := regexp.MustCompile(`<code>([a-z2-7]{5}-[a-z2-7]{5})</code>`).FindAllStringSubmatch(body, -1)
	require.Len(t, backupMatches, twofactor.BackupCodeCount)
	backupCodes := make([]string, 0, len(backupMatches))
	for _, m := range backupMatches {
		backupCodes = append(backupCodes, m[1])
	}

	// A fresh browser now parks at the challenge with no session issued.
	bob := newBrowser(t)
	resp, _ = tfPostForm(t, bob, srv.URL+tfLoginPath, loginForm("op@example.com"))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, tfChallenge, resp.Header.Get("Location"))
	require.Nil(t, jarCookie(t, bob, srv.URL, sessionCookieName))

	getResp, err := bob.Get(srv.URL + tfChallenge)
	require.NoError(t, err)
	require.NoError(t, getResp.Body.Close())
	require.Equal(t, http.StatusOK, getResp.StatusCode)

	// Wrong code is rejected without a session.
	resp, _ = tfPostForm(t, bob, srv.URL+tfChallenge, url.Values{"code": {"000000"}})
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Nil(t, jarCookie(t, bob, srv.URL, sessionCookieName))

	// Valid code with "remember this device" issues session + trust cookie.
	resetTOTPStep(t, raw, userID)
	resp, _ = tfPostForm(t, bob, srv.URL+tfChallenge,
		url.Values{"code": {totpNow(t, secret)}, "trust_device": {"1"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, pathControlPanel, resp.Header.Get("Location"))
	require.NotNil(t, jarCookie(t, bob, srv.URL, sessionCookieName))
	require.NotNil(t, jarCookie(t, bob, srv.URL, trustedDeviceCookieName))

	// The trusted device skips the challenge on the next login.
	resp, _ = tfPostForm(t, bob, srv.URL+tfLoginPath, loginForm("op@example.com"))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, pathControlPanel, resp.Header.Get("Location"))

	// A backup code works exactly once.
	carol := newBrowser(t)
	resp, _ = tfPostForm(t, carol, srv.URL+tfLoginPath, loginForm("op@example.com"))
	require.Equal(t, tfChallenge, resp.Header.Get("Location"))
	resp, _ = tfPostForm(t, carol, srv.URL+tfChallenge, url.Values{"code": {backupCodes[0]}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.NotNil(t, jarCookie(t, carol, srv.URL, sessionCookieName))

	dave := newBrowser(t)
	resp, _ = tfPostForm(t, dave, srv.URL+tfLoginPath, loginForm("op@example.com"))
	require.Equal(t, tfChallenge, resp.Header.Get("Location"))
	resp, _ = tfPostForm(t, dave, srv.URL+tfChallenge, url.Values{"code": {backupCodes[0]}})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "spent backup code must not work twice")

	// Repeated failures lock the challenge, and the lockout lapses.
	sawLocked := false
	for range twofactor.MaxAttempts + 1 {
		resp, _ = tfPostForm(t, dave, srv.URL+tfChallenge, url.Values{"code": {"000000"}})
		if resp.StatusCode == http.StatusTooManyRequests {
			sawLocked = true
			break
		}
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	}
	require.True(t, sawLocked, "challenge must lock after repeated failures")
	resetTOTPStep(t, raw, userID)
	resp, _ = tfPostForm(t, dave, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, secret)}})
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "valid code must not bypass an active lockout")
	_, err = raw.Exec(context.Background(),
		`UPDATE control_panel_user_totp SET locked_until = now() - interval '1 second' WHERE control_panel_user_id = $1`, userID)
	require.NoError(t, err)
	resp, _ = tfPostForm(t, dave, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, secret)}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, "lapsed lockout must allow a valid code again")

	t.Run("verify_path_cannot_bypass_challenge", func(t *testing.T) {
		verifyUserID := createVerifiedUser(t, raw, "unverified@example.com")
		_, err := raw.Exec(context.Background(),
			`UPDATE control_panel_users SET email_verified_at = NULL WHERE id = $1`, verifyUserID)
		require.NoError(t, err)
		key, err := twofactor.GenerateKey(twoFactorIssuer, "unverified@example.com")
		require.NoError(t, err)
		enc, err := cipher.Encrypt([]byte(key.Secret()))
		require.NoError(t, err)
		_, err = raw.Exec(context.Background(),
			`INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc, confirmed_at) VALUES ($1, $2, now())`,
			verifyUserID, enc)
		require.NoError(t, err)

		erin := newBrowser(t)
		resp, _ := tfPostForm(t, erin, srv.URL+tfLoginPath, loginForm("unverified@example.com"))
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		require.Equal(t, "/v1/control-panel/verify", resp.Header.Get("Location"))

		salt, err := verifycode.NewSalt()
		require.NoError(t, err)
		code, err := verifycode.GenerateCode()
		require.NoError(t, err)
		_, err = raw.Exec(context.Background(),
			`UPDATE control_panel_users
			 SET email_verification_code_hash = $1, email_verification_salt = $2,
			     email_verification_expires_at = now() + interval '15 minutes'
			 WHERE id = $3`, verifycode.HashCode([]byte(testEmailVerifySigningKey), salt, code), salt, verifyUserID)
		require.NoError(t, err)

		resp, _ = tfPostForm(t, erin, srv.URL+"/v1/control-panel/verify", url.Values{"code": {code}})
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, tfChallenge, resp.Header.Get("Location"), "verified 2FA user must land on the challenge, not the control panel")
		assert.Nil(t, jarCookie(t, erin, srv.URL, sessionCookieName))

		resetTOTPStep(t, raw, verifyUserID)
		resp, _ = tfPostForm(t, erin, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, key.Secret())}})
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, pathControlPanel, resp.Header.Get("Location"))
	})

	t.Run("undecryptable_secret_renders_unavailable", func(t *testing.T) {
		// Simulates an operator changing key material after enrollment: the
		// stored secret was sealed under a key this server doesn't have.
		mismatchID := createVerifiedUser(t, raw, "mismatch@example.com")
		foreignCipher, err := twofactor.NewCipher(strings.Repeat("cd", 32))
		require.NoError(t, err)
		key, err := twofactor.GenerateKey(twoFactorIssuer, "mismatch@example.com")
		require.NoError(t, err)
		enc, err := foreignCipher.Encrypt([]byte(key.Secret()))
		require.NoError(t, err)
		_, err = raw.Exec(context.Background(),
			`INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc, confirmed_at) VALUES ($1, $2, now())`,
			mismatchID, enc)
		require.NoError(t, err)

		ivan := newBrowser(t)
		resp, _ := tfPostForm(t, ivan, srv.URL+tfLoginPath, loginForm("mismatch@example.com"))
		require.Equal(t, tfChallenge, resp.Header.Get("Location"))
		resp, body := tfPostForm(t, ivan, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, key.Secret())}})
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		assert.Contains(t, body, "temporarily unavailable")
		assert.Nil(t, jarCookie(t, ivan, srv.URL, sessionCookieName))
	})

	t.Run("nil_cipher_fails_closed_for_enrolled_user", func(t *testing.T) {
		bare := chi.NewRouter()
		bare.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey)}))
		bareSrv := httptest.NewServer(bare)
		defer bareSrv.Close()

		frank := newBrowser(t)
		resp, body := tfPostForm(t, frank, bareSrv.URL+tfLoginPath, loginForm("op@example.com"))
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		assert.Contains(t, body, "unavailable")
		assert.Nil(t, jarCookie(t, frank, bareSrv.URL, sessionCookieName))

		// Un-enrolled users still log in; the account page explains that
		// enrollment is off.
		plainID := createVerifiedUser(t, raw, "plain@example.com")
		grace := newBrowser(t)
		resp, _ = tfPostForm(t, grace, bareSrv.URL+tfLoginPath, loginForm("plain@example.com"))
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		require.Equal(t, pathControlPanel, resp.Header.Get("Location"))
		_ = plainID
		pageResp, err := grace.Get(bareSrv.URL + pathControlPanelAccount)
		require.NoError(t, err)
		pageBody, err := io.ReadAll(pageResp.Body)
		require.NoError(t, err)
		require.NoError(t, pageResp.Body.Close())
		assert.Contains(t, string(pageBody), "Not available on this server")
	})

	t.Run("disable_restores_plain_login", func(t *testing.T) {
		csrf := latestCSRF(t, raw, userID)
		resetTOTPStep(t, raw, userID)
		resp, body := tfPostForm(t, dave, srv.URL+"/v1/control-panel/account/2fa/disable", url.Values{
			"_csrf":            {csrf},
			"current_password": {tfTestPassword},
			"code":             {totpNow(t, secret)},
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body, "Two-factor authentication disabled.")

		heidi := newBrowser(t)
		resp, _ = tfPostForm(t, heidi, srv.URL+tfLoginPath, loginForm("op@example.com"))
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, pathControlPanel, resp.Header.Get("Location"))
	})
}

// spentCodeChallenge turns on two-factor sign-in for one user, puts a second
// browser at the challenge, and marks each code of the current window as
// used. It returns that browser, the challenge URL and the secret.
func spentCodeChallenge(t *testing.T) (bob *http.Client, challengeURL, secret string) {
	t.Helper()
	pool, raw := startTwoFactorDB(t)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)

	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, TwoFactor: cipher, VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey)}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)

	userID := createVerifiedUser(t, raw, "replay@example.com")

	// Enroll 2FA to obtain the shared secret.
	admin := newBrowser(t)
	resp, _ := tfPostForm(t, admin, srv.URL+tfLoginPath, loginForm("replay@example.com"))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	csrf := latestCSRF(t, raw, userID)
	resp, body := tfPostForm(t, admin, srv.URL+"/v1/control-panel/account/2fa/setup", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	secretMatch := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`).FindStringSubmatch(body)
	require.Len(t, secretMatch, 2)
	secret = strings.ReplaceAll(secretMatch[1], " ", "")
	resp, _ = tfPostForm(t, admin, srv.URL+"/v1/control-panel/account/2fa/confirm",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// A fresh browser parks at the challenge.
	bob = newBrowser(t)
	resp, _ = tfPostForm(t, bob, srv.URL+tfLoginPath, loginForm("replay@example.com"))
	require.Equal(t, tfChallenge, resp.Header.Get("Location"))

	// Mark every code in the current skew window as already spent, so each
	// submission is a replay the atomic guard rejects (rows == 0).
	_, err = raw.Exec(context.Background(),
		`UPDATE control_panel_user_totp SET last_used_step = $1 WHERE control_panel_user_id = $2`,
		time.Now().Unix()/30+10, userID)
	require.NoError(t, err)
	return bob, srv.URL + tfChallenge, secret
}

// TestControlPanelTwoFactor_replayedValidCodeDoesNotLock guards the fix for the
// valid-code replay bug: resubmitting a cryptographically valid TOTP whose
// timestep is already spent must be rejected as a bad code but must never
// consume a lockout attempt. Only wrong codes count toward the lockout.
func TestControlPanelTwoFactor_replayedValidCodeDoesNotLock(t *testing.T) {
	bob, challengeURL, secret := spentCodeChallenge(t)

	// Replaying the valid-but-spent code well past the lockout cap must keep
	// returning 401 and never 429: a valid code releases its reserved attempt.
	for i := range twofactor.MaxAttempts + 2 {
		resp, _ := tfPostForm(t, bob, challengeURL, url.Values{"code": {totpNow(t, secret)}})
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode,
			"replay #%d must be rejected as a bad code, not locked out", i)
	}
}

// A used code gives back only its own attempt. The wrong codes before it stay
// counted, so the fifth wrong code is the last one before the lockout.
func TestControlPanelTwoFactor_should_keep_the_count_of_wrong_codes_when_a_used_code_is_sent(t *testing.T) {
	// Arrange
	bob, challengeURL, secret := spentCodeChallenge(t)
	codes := []string{"000000", "000000", "000000", "000000", totpNow(t, secret), "000000", "000000"}
	want := []int{
		http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized,
		http.StatusUnauthorized, http.StatusUnauthorized, http.StatusTooManyRequests,
	}

	// Act
	got := make([]int, 0, len(codes))
	for _, code := range codes {
		resp, _ := tfPostForm(t, bob, challengeURL, url.Values{"code": {code}})
		got = append(got, resp.StatusCode)
	}

	// Assert
	assert.Equal(t, want, got)
}

func TestControlPanelTwoFactor_secret_pages_should_send_no_store(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, TwoFactor: cipher, VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey)}))
	srv := httptest.NewServer(root)
	defer srv.Close()
	userID := createVerifiedUser(t, raw, "nostore@example.com")
	c := newBrowser(t)
	resp, _ := tfPostForm(t, c, srv.URL+tfLoginPath, loginForm("nostore@example.com"))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	csrf := latestCSRF(t, raw, userID)
	base := srv.URL + "/v1/control-panel/account/2fa"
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
	resetTOTPStep(t, raw, userID)
	resp, body = tfPostForm(t, c, base+"/backup-codes", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}})
	header("regenerated backup codes", resp, body, codesRe)

	// Assert
	assert.Equal(t, map[string]string{
		"setup": "no-store", "setup after a wrong code": "no-store",
		"backup codes after confirm": "no-store", "regenerated backup codes": "no-store",
	}, got)
}

const (
	userTOTPRows          = `SELECT count(*) FROM control_panel_user_totp WHERE control_panel_user_id = $1`
	userTOTPConfirmedRows = userTOTPRows + ` AND confirmed_at IS NOT NULL`
)

// startTwoFactorSetup posts the setup form with the test password and
// returns the secret as the setup page shows it, in groups.
func startTwoFactorSetup(t *testing.T, c *http.Client, base, csrf string) string {
	t.Helper()
	resp, body := tfPostForm(t, c, base+"/v1/control-panel/account/2fa/setup", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	shown := regexp.MustCompile(`<code>([A-Z2-7 ]+)</code>`).FindStringSubmatch(body)
	require.Len(t, shown, 2, "setup page must show the manual secret")
	return shown[1]
}

func TestControlPanelTwoFactor_setup_needs_the_current_password(t *testing.T) {
	s := startSSOPanel(t)
	twoFactorURL := s.url + "/v1/control-panel/account/2fa"
	confirmURL := twoFactorURL + "/confirm"
	const setPasswordFirst = "Set a password first: use the forgot-password page, then come back."
	// ssoSession signs in a user that has no password.
	ssoSession := func(t *testing.T, email, subject string) (*http.Client, string, int64) {
		t.Helper()
		userID := s.createSSOOnlyUser(t, email, subject)
		s.setGoogleUser(subject, email)
		c := newBrowser(t)
		s.signIn(t, c)
		return c, latestCSRF(t, s.raw, userID), userID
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
				userID := createVerifiedUser(t, s.raw, tt.email)
				c, csrf := s.passwordSession(t, tt.email, userID)
				tt.form.Set("_csrf", csrf)

				resp, body := tfPostForm(t, c, twoFactorURL+"/setup", tt.form)

				assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
				assert.Contains(t, body, "Current password is incorrect")
				assert.NotContains(t, body, "data:image/png")
				assert.Equal(t, 0, s.count(t, userTOTPRows, userID))
			})
		}
	})

	t.Run("should_refuse_a_user_with_no_password", func(t *testing.T) {
		c, csrf, userID := ssoSession(t, "no-password@example.com", "g-no-password")
		for _, step := range []string{"setup", "confirm"} {
			t.Run("at_"+step, func(t *testing.T) {
				resp, body := tfPostForm(t, c, twoFactorURL+"/"+step, url.Values{"_csrf": {csrf}, "code": {"000000"}})

				assert.Equal(t, http.StatusConflict, resp.StatusCode)
				assert.Contains(t, body, setPasswordFirst)
				assert.Equal(t, 0, s.count(t, userTOTPRows, userID))
			})
		}
	})

	t.Run("should_show_no_setup_form_to_a_user_with_no_password", func(t *testing.T) {
		c, _, _ := ssoSession(t, "no-password-page@example.com", "g-no-password-page")

		_, page := browserGet(t, c, s.url+pathControlPanelAccount)

		assert.Contains(t, page, setPasswordFirst)
		assert.NotContains(t, page, "/v1/control-panel/account/2fa/setup")
	})

	t.Run("should_not_enable_a_pending_secret_of_a_user_with_no_password", func(t *testing.T) {
		const email = "no-password-pending@example.com"
		c, csrf, userID := ssoSession(t, email, "g-no-password-pending")
		cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
		require.NoError(t, err)
		key, err := twofactor.GenerateKey(twoFactorIssuer, email)
		require.NoError(t, err)
		enc, err := cipher.Encrypt([]byte(key.Secret()))
		require.NoError(t, err)
		_, err = s.raw.Exec(context.Background(),
			`INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc) VALUES ($1, $2)`, userID, enc)
		require.NoError(t, err)

		resp, _ := tfPostForm(t, c, confirmURL, url.Values{"_csrf": {csrf}, "code": {totpNow(t, key.Secret())}})

		assert.Equal(t, http.StatusConflict, resp.StatusCode)
		assert.Equal(t, 0, s.count(t, userTOTPConfirmedRows, userID))
	})

	t.Run("should_refuse_confirm_with_a_wrong_password_and_not_show_the_secret", func(t *testing.T) {
		const email = "confirm-wrong@example.com"
		userID := createVerifiedUser(t, s.raw, email)
		c, csrf := s.passwordSession(t, email, userID)
		shown := startTwoFactorSetup(t, c, s.url, csrf)
		code := totpNow(t, strings.ReplaceAll(shown, " ", ""))

		resp, body := tfPostForm(t, c, confirmURL, url.Values{"_csrf": {csrf}, "current_password": {"not-the-password"}, "code": {code}})

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.Contains(t, body, "Current password is incorrect")
		assert.NotContains(t, body, shown)
		assert.NotContains(t, body, "data:image/png")
		assert.Equal(t, 0, s.count(t, userTOTPConfirmedRows, userID))
	})

	t.Run("should_show_the_secret_again_after_a_wrong_code", func(t *testing.T) {
		const email = "confirm-wrong-code@example.com"
		userID := createVerifiedUser(t, s.raw, email)
		c, csrf := s.passwordSession(t, email, userID)
		shown := startTwoFactorSetup(t, c, s.url, csrf)

		resp, body := tfPostForm(t, c, confirmURL, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {"000000"}})

		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		assert.Contains(t, body, shown)
		assert.Contains(t, body, `name="current_password"`)
	})

	t.Run("should_enable_two_factor_with_the_password_and_the_code", func(t *testing.T) {
		const email = "confirm-ok@example.com"
		userID := createVerifiedUser(t, s.raw, email)
		c, csrf := s.passwordSession(t, email, userID)
		shown := startTwoFactorSetup(t, c, s.url, csrf)
		code := totpNow(t, strings.ReplaceAll(shown, " ", ""))

		resp, body := tfPostForm(t, c, confirmURL, url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}, "code": {code}})

		assert.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Equal(t, 1, s.count(t, userTOTPConfirmedRows, userID))
	})

	t.Run("should_throttle_setup_above_the_burst", func(t *testing.T) {
		const email = "throttle@example.com"
		userID := createVerifiedUser(t, s.raw, email)
		cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
		require.NoError(t, err)
		limited := chi.NewRouter()
		limited.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
			Pool:             db.NewPool(s.raw),
			Config:           controlpanel.Config{Mount: true},
			TwoFactor:        cipher,
			VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
			Limiter:  ratelimit.NewCacheLimiter(memory.New()),
			Registry: prometheus.NewRegistry(),
		}))
		srv := httptest.NewServer(limited)
		defer srv.Close()
		c := newBrowser(t)
		resp, body := tfPostForm(t, c, srv.URL+tfLoginPath, loginForm(email))
		require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
		form := url.Values{"_csrf": {latestCSRF(t, s.raw, userID)}}
		statuses := map[int]int{}

		// The sign-in spent from the same bucket, so the count of refused
		// requests is not exact.
		for range int(ratelimit.AuthIPBurst) + 1 {
			resp, _ := tfPostForm(t, c, srv.URL+"/v1/control-panel/account/2fa/setup", form)
			statuses[resp.StatusCode]++
		}

		assert.NotZero(t, statuses[http.StatusTooManyRequests], statuses)
	})
}
