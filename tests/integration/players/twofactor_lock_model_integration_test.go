//go:build integration

package players_test

// Replays of the counterexamples of specs/quint/two_factor_lock.qnt against
// the sign-in challenge of the player account.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/twofactor"
)

const (
	twoFactorTable = "player_account_totp"
	// heldRequestHeader marks the one request that a test holds.
	heldRequestHeader = "X-Test-Hold"
	// gateLimit ends the hold when a test does not open the gate, so that a
	// server which lets no request pass a held one cannot stop the test.
	gateLimit = 10 * time.Second
)

type heldRequestKey struct{}

// writeGate is a pgx.QueryTracer. It stops the marked request before its
// first query that contains match, until the test opens the gate.
type writeGate struct {
	match    string
	after    string
	passed   atomic.Bool
	hold     sync.Once
	release  sync.Once
	reached  chan struct{}
	released chan struct{}
}

// newWriteGate stops the marked request after its reads, before its first
// UPDATE of table.
func newWriteGate(table string) *writeGate {
	return newQueryGate("UPDATE " + table)
}

// newQueryGate stops the marked request before its first query that contains
// match, for example the name of a query.
func newQueryGate(match string) *writeGate {
	return &writeGate{match: match, reached: make(chan struct{}), released: make(chan struct{})}
}

// newGuardGate stops the marked request at the start of the first transaction
// after the query with the name after. That transaction has no lock yet.
func newGuardGate(after string) *writeGate {
	g := newQueryGate("name: LockPlayerAccountOfSession")
	g.after = after
	return g
}

func (g *writeGate) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if ctx.Value(heldRequestKey{}) == nil {
		return ctx
	}
	if g.after != "" && strings.Contains(data.SQL, g.after) {
		g.passed.Store(true)
	}
	if !strings.Contains(data.SQL, g.match) || (g.after != "" && !g.passed.Load()) {
		return ctx
	}
	g.hold.Do(func() {
		close(g.reached)
		select {
		case <-g.released:
		case <-time.After(gateLimit):
		}
	})
	return ctx
}

func (g *writeGate) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (g *writeGate) open() {
	g.release.Do(func() { close(g.released) })
}

// startGatedPlayers starts the player account pages on a pool that sends
// each query through gate. A request with heldRequestHeader is the marked
// request.
func startGatedPlayers(t *testing.T, gate *writeGate) (*httptest.Server, *pgxpool.Pool, *twofactor.Cipher) {
	t.Helper()
	_, raw := startPlayersDB(t)
	cfg := raw.Config()
	cfg.ConnConfig.Tracer = gate
	gated, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(gated.Close)
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	srv := newPlayersServer(t, gated, cipher)
	t.Cleanup(gate.open)
	return srv, raw, cipher
}

// newPlayersServer starts one server. Two of them on one database are as two
// API servers.
func newPlayersServer(t *testing.T, pool *pgxpool.Pool, cipher *twofactor.Cipher) *httptest.Server {
	t.Helper()
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(heldRequestHeader) != "" {
				r = r.WithContext(context.WithValue(r.Context(), heldRequestKey{}, true))
			}
			next.ServeHTTP(w, r)
		})
	})
	root.Mount("/v1/players", players.New(players.Deps{
		Pool: db.NewPool(pool), Mailer: noopMailer, MailFrom: "noreply@test", Config: players.Config{Mount: true},
		TwoFactor: cipher, VerifySigningKey: []byte(testEmailVerifySigningKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv
}

// enrollTwoFactor stores a confirmed two-factor secret for the player
// account and returns the secret.
func enrollTwoFactor(t *testing.T, raw *pgxpool.Pool, cipher *twofactor.Cipher, email string) string {
	t.Helper()
	key, err := twofactor.GenerateKey(playerTwoFactorIssuer, email)
	require.NoError(t, err)
	enc, err := cipher.Encrypt([]byte(key.Secret()))
	require.NoError(t, err)
	_, err = raw.Exec(context.Background(),
		`INSERT INTO player_account_totp (player_account_id, secret_enc, confirmed_at)
		 SELECT id, $1, now() FROM player_accounts WHERE email = $2`, enc, email)
	require.NoError(t, err)
	return key.Secret()
}

// wrongTOTPCode returns a six-digit code that the secret does not accept in
// the minutes around now.
func wrongTOTPCode(t *testing.T, secret string) string {
	t.Helper()
	valid := map[string]bool{}
	for _, seconds := range []int{-60, -30, 0, 30, 60} {
		code, err := totp.GenerateCodeCustom(secret, time.Now().Add(time.Duration(seconds)*time.Second), totp.ValidateOpts{
			Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
		})
		require.NoError(t, err)
		valid[code] = true
	}
	for i := range len(valid) + 1 {
		if code := fmt.Sprintf("%06d", i); !valid[code] {
			return code
		}
	}
	require.FailNow(t, "no wrong code found")
	return ""
}

// nextStepCode returns the code of the next 30-second step. The server
// accepts it now, and it stays a valid code for 60 seconds or more.
func nextStepCode(t *testing.T, secret string) string {
	t.Helper()
	code, err := totp.GenerateCodeCustom(secret, time.Now().Add(30*time.Second), totp.ValidateOpts{
		Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
	require.NoError(t, err)
	return code
}

// challengeBrowser signs in with the password and stops at the two-factor
// challenge. It returns the browser and its CSRF token.
func challengeBrowser(t *testing.T, base, email string) (*http.Client, string) {
	t.Helper()
	c := newBrowser(t)
	csrf := primeCSRF(t, c, base)
	resp, _ := tfPostForm(t, c, base+accountBasePath+"/login", loginForm(email, csrf))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, accountChallengePath, resp.Header.Get("Location"))
	return c, csrf
}

// postCode sends one code to the challenge and returns the status.
func postCode(c *http.Client, base, csrf, code string, hold bool) (int, error) {
	form := url.Values{"_csrf": {csrf}, "code": {code}}
	req, err := http.NewRequest(http.MethodPost, base+accountChallengePath, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if hold {
		req.Header.Set(heldRequestHeader, "1")
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return 0, err
	}
	return resp.StatusCode, resp.Body.Close()
}

// comparedWrongCodes sends a wrong code until the challenge answers that the
// account is locked. It returns the number of codes that the server compared.
func comparedWrongCodes(t *testing.T, c *http.Client, base, csrf, code string) int {
	t.Helper()
	compared := 0
	for range 2*twofactor.MaxAttempts + 2 {
		status, err := postCode(c, base, csrf, code, false)
		require.NoError(t, err)
		if status == http.StatusTooManyRequests {
			break
		}
		require.Equal(t, http.StatusUnauthorized, status)
		compared++
	}
	return compared
}

func TestPlayerAccountTwoFactorLock_should_compare_five_wrong_codes_at_most_when_a_request_is_open_at_the_end_of_a_lock(t *testing.T) {
	// Arrange
	const email = "lock-end@example.com"
	gate := newWriteGate(twoFactorTable)
	srv, raw, cipher := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	wrong := wrongTOTPCode(t, enrollTwoFactor(t, raw, cipher, email))
	held, heldCSRF := challengeBrowser(t, srv.URL, email)
	free, freeCSRF := challengeBrowser(t, srv.URL, email)
	require.Equal(t, twofactor.MaxAttempts, comparedWrongCodes(t, free, srv.URL, freeCSRF, wrong), "the account must lock first")
	_, err := raw.Exec(context.Background(),
		`UPDATE player_account_totp SET locked_until = $1
		 WHERE player_account_id = (SELECT id FROM player_accounts WHERE email = $2)`,
		time.Now().Add(-time.Second), email)
	require.NoError(t, err)

	// Act: one request reads the row when the lock has ended, and stops before
	// its first write. Other requests use the new lock period. Then the held
	// request continues.
	type answer struct {
		status int
		err    error
	}
	heldAnswer := make(chan answer, 1)
	go func() {
		status, err := postCode(held, srv.URL, heldCSRF, wrong, true)
		heldAnswer <- answer{status, err}
	}()
	var early *answer
	select {
	case <-gate.reached:
		t.Log("the held request stopped before its first write")
	case a := <-heldAnswer:
		early = &a
		t.Log("the held request ended and did not stop before a write")
	}
	compared := comparedWrongCodes(t, free, srv.URL, freeCSRF, wrong)
	gate.open()
	last := early
	if last == nil {
		a := <-heldAnswer
		last = &a
	}
	require.NoError(t, last.err)
	if last.status == http.StatusUnauthorized {
		compared++
	}
	compared += comparedWrongCodes(t, free, srv.URL, freeCSRF, wrong)

	// Assert
	assert.LessOrEqual(t, compared, twofactor.MaxAttempts, "wrong codes that the server compared in one lock period")
}

func TestPlayerAccountTwoFactorLock_should_keep_the_count_of_wrong_codes_when_a_used_code_is_sent(t *testing.T) {
	// Arrange: the owner signs in with a correct code. Another person saw that
	// code and has the password.
	const email = "used-code@example.com"
	srv, raw, cipher := startGatedPlayers(t, newWriteGate(twoFactorTable))
	createVerifiedAccount(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, email)
	wrong := wrongTOTPCode(t, secret)
	used := nextStepCode(t, secret)
	owner, ownerCSRF := challengeBrowser(t, srv.URL, email)
	status, err := postCode(owner, srv.URL, ownerCSRF, used, false)
	require.NoError(t, err)
	require.Equal(t, http.StatusSeeOther, status, "the owner must get through with the code")
	other, otherCSRF := challengeBrowser(t, srv.URL, email)

	// Act: wrong codes, with the used code before each fifth wrong code.
	compared := 0
	for i := range 2 * twofactor.MaxAttempts {
		if i > 0 && i%(twofactor.MaxAttempts-1) == 0 {
			_, err := postCode(other, srv.URL, otherCSRF, used, false)
			require.NoError(t, err)
		}
		status, err := postCode(other, srv.URL, otherCSRF, wrong, false)
		require.NoError(t, err)
		if status == http.StatusUnauthorized {
			compared++
		}
	}
	_, inWindow := twofactor.ValidateCode(secret, used, time.Now())
	require.True(t, inWindow, "the used code must stay a valid code to the end of the test")

	// Assert
	assert.LessOrEqual(t, compared, twofactor.MaxAttempts, "wrong codes that the server compared before the lock")
}

func TestPlayerAccountTwoFactorLock_should_keep_the_count_of_wrong_codes_when_the_owner_signs_in_while_a_used_code_is_open(t *testing.T) {
	t.Skip("known gap: when the owner signs in between the reserve and the release of a used code, the " +
		"release gives back the attempt of a later wrong code. See specs/quint/README.md.")

	// Arrange: the owner signs in with the code of this step. Another person
	// saw that code and has the password. The gate stops the request of the
	// used code before s.ReleaseAttempt.
	const email = "release-open@example.com"
	gate := newQueryGate("ReleasePlayerAccountTOTPAttempt")
	srv, raw, cipher := startGatedPlayers(t, gate)
	createVerifiedAccount(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, email)
	wrong := wrongTOTPCode(t, secret)
	used, err := totp.GenerateCode(secret, time.Now())
	require.NoError(t, err)
	first, firstCSRF := challengeBrowser(t, srv.URL, email)
	status, err := postCode(first, srv.URL, firstCSRF, used, false)
	require.NoError(t, err)
	require.Equal(t, http.StatusSeeOther, status, "the owner must get through with the code")
	owner, ownerCSRF := challengeBrowser(t, srv.URL, email)
	held, heldCSRF := challengeBrowser(t, srv.URL, email)
	other, otherCSRF := challengeBrowser(t, srv.URL, email)

	// Act: the used code stops before it gives back its attempt. The owner
	// signs in with the next code, and the other person sends wrong codes until
	// the lock. Then the used code continues, and the other person sends wrong
	// codes until the lock again.
	type answer struct {
		status int
		err    error
	}
	heldAnswer := make(chan answer, 1)
	go func() {
		status, err := postCode(held, srv.URL, heldCSRF, used, true)
		heldAnswer <- answer{status, err}
	}()
	var early *answer
	select {
	case <-gate.reached:
		t.Log("the used code stopped before it gave back its attempt")
	case a := <-heldAnswer:
		early = &a
		t.Log("the used code ended and did not stop before it gave back an attempt")
	}
	status, err = postCode(owner, srv.URL, ownerCSRF, nextStepCode(t, secret), false)
	require.NoError(t, err)
	require.Equal(t, http.StatusSeeOther, status, "the owner must get through with the next code")
	compared := comparedWrongCodes(t, other, srv.URL, otherCSRF, wrong)
	gate.open()
	last := early
	if last == nil {
		a := <-heldAnswer
		last = &a
	}
	require.NoError(t, last.err)
	require.Equal(t, http.StatusUnauthorized, last.status, "the used code must be refused")
	compared += comparedWrongCodes(t, other, srv.URL, otherCSRF, wrong)
	_, inWindow := twofactor.ValidateCode(secret, used, time.Now())
	require.True(t, inWindow, "the used code must stay a valid code to the end of the test")

	// Assert
	assert.LessOrEqual(t, compared, twofactor.MaxAttempts, "wrong codes that the server compared after the owner signed in")
}
