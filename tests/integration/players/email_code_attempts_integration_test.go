//go:build integration

package players_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// Replay tests for specs/quint/email_code_attempts.qnt, player account copy.
// Each test puts the SQL statements of two requests in the order of a
// counterexample of the model. The test gives one request a name, and a pgx
// tracer stops that request before one statement until the test lets it go.

const (
	codeRequestHeader = "X-Replay-Request"
	codeRequestHeld   = "held"
	codeHoldLimit     = 30 * time.Second
	codeAccountEmail  = "pending@example.com"
)

type codeRequestKey struct{}

var mailedCode = regexp.MustCompile(`code is (\d+)`)

// statementHold stops one request before the statement with this sqlc name.
type statementHold struct {
	statement string
	reached   chan struct{}
	release   chan struct{}
	once      sync.Once
}

// end lets the held request go on. It can run more than once.
func (h *statementHold) end() { h.once.Do(func() { close(h.release) }) }

// statementGate is the tracer of the pool that the player website uses. Each
// request is one transaction, and its first read locks the row. The stop is
// before the statement, inside that transaction, so a request at its stop
// keeps the row lock.
type statementGate struct {
	mu    sync.Mutex
	holds map[string]*statementHold
	stop  chan struct{}
}

func (g *statementGate) hold(statement string) *statementHold {
	h := &statementHold{statement: statement, reached: make(chan struct{}), release: make(chan struct{})}
	g.mu.Lock()
	g.holds[codeRequestHeld] = h
	g.mu.Unlock()
	return h
}

func (g *statementGate) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	name, _ := ctx.Value(codeRequestKey{}).(string)
	g.mu.Lock()
	h := g.holds[name]
	if h == nil || !strings.Contains(data.SQL, "-- name: "+h.statement+" ") {
		g.mu.Unlock()
		return ctx
	}
	delete(g.holds, name)
	g.mu.Unlock()
	close(h.reached)
	select {
	case <-h.release:
	case <-ctx.Done():
	case <-g.stop:
	}
	return ctx
}

func (g *statementGate) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// codeAttempts is a player website with one player account whose owner has
// signed in with the password and has not typed the code of the mail.
type codeAttempts struct {
	t      *testing.T
	gate   *statementGate
	raw    *pgxpool.Pool
	mail   *mailer.Recorder
	url    string
	client *http.Client
	csrf   string
}

func newCodeAttempts(t *testing.T) *codeAttempts {
	t.Helper()
	_, raw := startPlayersDB(t)
	gate := &statementGate{holds: map[string]*statementHold{}, stop: make(chan struct{})}
	cfg := raw.Config()
	cfg.ConnConfig.Tracer = gate
	traced, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	mail := &mailer.Recorder{}
	root := chi.NewRouter()
	root.Mount("/v1/players", players.New(players.Deps{
		Pool:             db.NewPool(traced),
		Mailer:           mail,
		MailFrom:         "noreply@test",
		Config:           players.Config{Mount: true},
		VerifySigningKey: []byte(testEmailVerifySigningKey),
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), codeRequestKey{}, r.Header.Get(codeRequestHeader))
		root.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)
	// Runs before srv.Close, which waits for the requests that are open.
	t.Cleanup(func() { close(gate.stop) })

	createVerifiedAccount(t, raw, codeAccountEmail)
	_, err = raw.Exec(context.Background(), `UPDATE player_accounts SET email_verified_at = NULL WHERE email = $1`, codeAccountEmail)
	require.NoError(t, err)
	client := newBrowser(t)
	csrf := primeCSRF(t, client, srv.URL)
	resp, _ := tfPostForm(t, client, srv.URL+accountBasePath+"/login", loginForm(codeAccountEmail, csrf))
	require.Equal(t, accountBasePath+"/verify", resp.Header.Get("Location"))
	return &codeAttempts{t: t, gate: gate, raw: raw, mail: mail, url: srv.URL, client: client, csrf: csrf}
}

// post returns the status of the answer, or 0 when the request failed.
func (e *codeAttempts) post(name, path string, form url.Values) int {
	form.Set("_csrf", e.csrf)
	req, err := http.NewRequest(http.MethodPost, e.url+accountBasePath+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(codeRequestHeader, name)
	resp, err := e.client.Do(req)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (e *codeAttempts) verify(name, code string) int {
	return e.post(name, "/verify", url.Values{"code": {code}})
}

func (e *codeAttempts) resend(name string) int {
	return e.post(name, "/verify/resend", url.Values{})
}

// startHeld sends a request in the background. It returns when the request
// is at its hold.
func (e *codeAttempts) startHeld(h *statementHold, send func() int) <-chan int {
	e.t.Helper()
	done := make(chan int, 1)
	go func() { done <- send() }()
	select {
	case <-h.reached:
	case status := <-done:
		require.FailNowf(e.t, "the request ended before its hold", "status %d", status)
	case <-time.After(codeHoldLimit):
		require.FailNow(e.t, "the request did not get to its hold")
	}
	return done
}

// whileHeld sends a request while the held request is at its stop, and
// returns the status of its answer. When the request waits for a lock, the
// stop ends, so the held request ends first. The order of a counterexample
// needs the request to end while the held request is at its stop.
func (e *codeAttempts) whileHeld(h *statementHold, send func() int) int {
	e.t.Helper()
	done := make(chan int, 1)
	go func() { done <- send() }()
	limit := time.After(codeHoldLimit)
	for !e.waitsForLock() {
		select {
		case status := <-done:
			return status
		case <-limit:
			require.FailNow(e.t, "the request did not end and did not wait for a lock")
		case <-time.After(20 * time.Millisecond):
		}
	}
	e.t.Log("the request waits for a lock, so the held request ends first")
	h.end()
	select {
	case status := <-done:
		return status
	case <-time.After(codeHoldLimit):
		require.FailNow(e.t, "the request did not end after the stop ended")
		return 0
	}
}

// waitsForLock reports whether a database session waits for a lock.
func (e *codeAttempts) waitsForLock() bool {
	e.t.Helper()
	var n int
	require.NoError(e.t, e.raw.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
	return n > 0
}

// code is the code of the last mail.
func (e *codeAttempts) code() string {
	e.t.Helper()
	sent := e.mail.Snapshot()
	require.NotEmpty(e.t, sent)
	m := mailedCode.FindStringSubmatch(sent[len(sent)-1].Body)
	require.Len(e.t, m, 2)
	return m[1]
}

// wrongGuess is a code from the real generator that is not the right code.
func (e *codeAttempts) wrongGuess(right string) string {
	e.t.Helper()
	for {
		guess, err := verifycode.GenerateCode()
		require.NoError(e.t, err)
		if guess != right {
			return guess
		}
	}
}

// endCooldown is the time verifycode.ResendCooldown that passes.
func (e *codeAttempts) endCooldown() {
	e.t.Helper()
	_, err := e.raw.Exec(context.Background(),
		`UPDATE player_accounts SET email_verification_last_sent_at = $1 WHERE email = $2`,
		time.Now().Add(-2*verifycode.ResendCooldown), codeAccountEmail)
	require.NoError(e.t, err)
}

// endLock is the time verifycode.LockoutDuration that passes.
func (e *codeAttempts) endLock() {
	e.t.Helper()
	_, err := e.raw.Exec(context.Background(),
		`UPDATE player_accounts SET email_verification_locked_until = $1 WHERE email = $2`,
		time.Now().Add(-time.Minute), codeAccountEmail)
	require.NoError(e.t, err)
}

func (e *codeAttempts) locked() bool {
	e.t.Helper()
	var locked bool
	require.NoError(e.t, e.raw.QueryRow(context.Background(),
		`SELECT COALESCE(email_verification_locked_until > now(), false) FROM player_accounts WHERE email = $1`,
		codeAccountEmail).Scan(&locked))
	return locked
}

func (e *codeAttempts) verified() bool {
	e.t.Helper()
	var verified bool
	require.NoError(e.t, e.raw.QueryRow(context.Background(),
		`SELECT email_verified_at IS NOT NULL FROM player_accounts WHERE email = $1`, codeAccountEmail).Scan(&verified))
	return verified
}

// guessUntilLocked sends wrong guesses until the player account is locked.
// It returns the number of guesses that the server compared with a code.
// Each guess is for a new code, so the lock comes when the code has attempts
// left. A verify request that finds no attempt rolls back, and its clear of
// an ended lock with it.
func (e *codeAttempts) guessUntilLocked() int {
	e.t.Helper()
	compared := 0
	for range 2 * verifycode.MaxLifetimeAttempts {
		e.endCooldown()
		e.resend("")
		if e.verify("", e.wrongGuess(e.code())) == http.StatusUnauthorized {
			compared++
			continue
		}
		if e.locked() {
			return compared
		}
	}
	require.FailNow(e.t, "the player account did not get a lock")
	return compared
}

// Counterexample of comparesPerCodeBounded. A verify request reads the code.
// The code gets all its wrong guesses, and a new code replaces it. Then the
// request compares its guess with the code that it read, so the code gets
// one compare more than its attempts. The row lock of the first read makes
// the guesses wait until the request ends.
func TestPlayerAccountVerify_should_compare_one_code_no_more_times_than_its_attempts(t *testing.T) {
	e := newCodeAttempts(t)
	first := e.code()
	heldGuess := e.wrongGuess(first)
	guesses := make([]string, verifycode.MaxAttempts)
	for i := range guesses {
		guesses[i] = e.wrongGuess(first)
	}
	compared := 0
	count := func(status int) {
		if status == http.StatusUnauthorized {
			compared++
		}
	}
	held := e.gate.hold("ReservePlayerAccountVerifyAttempt")
	done := e.startHeld(held, func() int { return e.verify(codeRequestHeld, heldGuess) })
	count(e.whileHeld(held, func() int { return e.verify("", guesses[0]) }))
	for _, guess := range guesses[1:] {
		count(e.verify("", guess))
	}
	e.endCooldown()
	e.resend("")

	held.end()
	count(<-done)

	assert.LessOrEqual(t, compared, verifycode.MaxAttempts)
}

// Counterexample of comparesPerPeriodBounded, noCompareForgotten and
// activeLockStays. Two verify requests read a lock that has ended. The first
// one starts the lifetime count again. The guesses after it set a new lock.
// Then the second one starts the count again and removes the new lock. The
// row lock of the first read makes the other requests wait until the second
// one ends.
func TestPlayerAccountVerify_should_keep_the_lifetime_limit_when_a_lock_ends(t *testing.T) {
	e := newCodeAttempts(t)
	e.guessUntilLocked()
	e.endLock()
	e.endCooldown()
	e.resend("")
	code := e.code()
	heldGuess := e.wrongGuess(code)
	firstGuess := e.wrongGuess(code)
	held := e.gate.hold("ClearPlayerAccountVerificationLock")
	done := e.startHeld(held, func() int { return e.verify(codeRequestHeld, heldGuess) })
	compared := 0
	if e.whileHeld(held, func() int { return e.verify("", firstGuess) }) == http.StatusUnauthorized {
		compared++
	}
	compared += e.guessUntilLocked()

	held.end()
	if <-done == http.StatusUnauthorized {
		compared++
	}
	compared += e.guessUntilLocked()

	assert.LessOrEqual(t, compared, verifycode.MaxLifetimeAttempts)
}

// Counterexample of newCodeWaitsForCooldown. Two requests for a new code read
// the row when the cooldown is over. Each one writes a code and mails it. The
// row lock of the first read makes the second request wait, and then it reads
// the new cooldown.
func TestPlayerAccountVerify_should_mail_one_code_for_two_requests_at_the_same_time(t *testing.T) {
	e := newCodeAttempts(t)
	before := len(e.mail.Snapshot())
	e.endCooldown()
	held := e.gate.hold("SetPlayerAccountVerificationCode")
	done := e.startHeld(held, func() int { return e.resend(codeRequestHeld) })

	e.whileHeld(held, func() int { return e.resend("") })
	held.end()
	<-done

	assert.Equal(t, 1, len(e.mail.Snapshot())-before)
}
