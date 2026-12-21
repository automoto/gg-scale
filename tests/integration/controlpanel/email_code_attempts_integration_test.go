//go:build integration

// e2e:bucket a

package controlpanel_test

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

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// Replay tests for specs/quint/email_code_attempts.qnt, control panel copy.
// Each test puts the SQL statements of two requests in the order of a
// counterexample of the model. The test gives one request a name, and a pgx
// tracer stops that request before one statement until the test lets it go.

const (
	codeRequestHeader = "X-Replay-Request"
	codeRequestHeld   = "held"
	codeHoldLimit     = 30 * time.Second
)

type codeRequestKey struct{}

var mailedCode = regexp.MustCompile(`code is (\d+)`)

// statementHold stops one request before the statement with this sqlc name.
type statementHold struct {
	statement string
	reached   chan struct{}
	release   chan struct{}
}

// statementGate is the tracer of the pool that the control panel uses. The
// stop is after the BEGIN of the statement's transaction. At READ COMMITTED a
// transaction that only did BEGIN has no snapshot and no lock, so the stop is
// the same as a wait before the transaction.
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

// codeAttempts is a control panel with one user who has signed in with the
// password and has not typed the code of the mail.
type codeAttempts struct {
	t      *testing.T
	gate   *statementGate
	raw    *pgxpool.Pool
	mail   *mailer.Recorder
	url    string
	client *http.Client
	userID int64
}

func newCodeAttempts(t *testing.T) *codeAttempts {
	t.Helper()
	_, raw := startTwoFactorDB(t)
	gate := &statementGate{holds: map[string]*statementHold{}, stop: make(chan struct{})}
	cfg := raw.Config()
	cfg.ConnConfig.Tracer = gate
	traced, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	mail := &mailer.Recorder{}
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool:             db.NewPool(traced),
		Config:           controlpanel.Config{Mount: true, MailFrom: "noreply@test"},
		Mailer:           mail,
		VerifySigningKey: []byte(testEmailVerifySigningKey),
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), codeRequestKey{}, r.Header.Get(codeRequestHeader))
		root.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)
	// Runs before srv.Close, which waits for the requests that are open.
	t.Cleanup(func() { close(gate.stop) })

	const email = "pending@example.com"
	userID := createVerifiedUser(t, raw, email)
	_, err = raw.Exec(context.Background(), `UPDATE control_panel_users SET email_verified_at = NULL WHERE id = $1`, userID)
	require.NoError(t, err)
	client := newBrowser(t)
	resp, _ := tfPostForm(t, client, srv.URL+tfLoginPath, loginForm(email))
	require.Equal(t, pathControlPanel+"/verify", resp.Header.Get("Location"))
	return &codeAttempts{t: t, gate: gate, raw: raw, mail: mail, url: srv.URL, client: client, userID: userID}
}

// post returns the status of the answer, or 0 when the request failed.
func (e *codeAttempts) post(name, path string, form url.Values) int {
	req, err := http.NewRequest(http.MethodPost, e.url+pathControlPanel+path, strings.NewReader(form.Encode()))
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
		`UPDATE control_panel_users SET email_verification_last_sent_at = $1 WHERE id = $2`,
		time.Now().Add(-2*verifycode.ResendCooldown), e.userID)
	require.NoError(e.t, err)
}

// endLock is the time verifycode.LockoutDuration that passes.
func (e *codeAttempts) endLock() {
	e.t.Helper()
	_, err := e.raw.Exec(context.Background(),
		`UPDATE control_panel_users SET email_verification_locked_until = $1 WHERE id = $2`,
		time.Now().Add(-time.Minute), e.userID)
	require.NoError(e.t, err)
}

func (e *codeAttempts) locked() bool {
	e.t.Helper()
	var locked bool
	require.NoError(e.t, e.raw.QueryRow(context.Background(),
		`SELECT COALESCE(email_verification_locked_until > now(), false) FROM control_panel_users WHERE id = $1`,
		e.userID).Scan(&locked))
	return locked
}

func (e *codeAttempts) verified() bool {
	e.t.Helper()
	var verified bool
	require.NoError(e.t, e.raw.QueryRow(context.Background(),
		`SELECT email_verified_at IS NOT NULL FROM control_panel_users WHERE id = $1`, e.userID).Scan(&verified))
	return verified
}

// guessUntilLocked sends wrong guesses until the user is locked. When a code
// has no attempt left, the cooldown passes and the user asks for a new code.
// It returns the number of guesses that the server compared with a code.
func (e *codeAttempts) guessUntilLocked() int {
	e.t.Helper()
	compared := 0
	for range 4 * verifycode.MaxLifetimeAttempts {
		if e.verify("", e.wrongGuess(e.code())) == http.StatusUnauthorized {
			compared++
			continue
		}
		if e.locked() {
			return compared
		}
		e.endCooldown()
		e.resend("")
	}
	require.FailNow(e.t, "the user did not get a lock")
	return compared
}

// Counterexample of comparesPerCodeBounded and replacedCodeIsDead. A verify
// request reads the code. The code gets all its wrong guesses, and a new code
// replaces it. Then the request compares its guess with the code that it read.
func TestControlPanelVerify_should_refuse_a_code_that_had_all_its_wrong_guesses(t *testing.T) {
	t.Skip("known gap: a verify request that read a code is still accepted after the code had all its wrong guesses and a new code replaced it. See specs/quint/README.md.")
	e := newCodeAttempts(t)
	first := e.code()
	held := e.gate.hold("ReserveControlPanelVerifyAttempt")
	done := e.startHeld(held, func() int { return e.verify(codeRequestHeld, first) })
	for range verifycode.MaxAttempts {
		e.verify("", e.wrongGuess(first))
	}
	e.endCooldown()
	e.resend("")

	close(held.release)
	<-done

	assert.False(t, e.verified())
}

// Counterexample of comparesPerPeriodBounded, noCompareForgotten and
// activeLockStays. Two verify requests read a lock that has ended. The first
// one starts the lifetime count again. The guesses after it set a new lock.
// Then the second one starts the count again and removes the new lock.
func TestControlPanelVerify_should_keep_the_lifetime_limit_when_a_lock_ends(t *testing.T) {
	t.Skip("known gap: a verify request that read an ended lock starts the lifetime count again and removes a new lock, so wrong guesses are forgotten. See specs/quint/README.md.")
	e := newCodeAttempts(t)
	e.guessUntilLocked()
	e.endLock()
	e.endCooldown()
	e.resend("")
	guess := e.wrongGuess(e.code())
	held := e.gate.hold("ClearControlPanelUserVerificationLock")
	done := e.startHeld(held, func() int { return e.verify(codeRequestHeld, guess) })
	compared := e.guessUntilLocked()

	close(held.release)
	if <-done == http.StatusUnauthorized {
		compared++
	}
	compared += e.guessUntilLocked()

	assert.LessOrEqual(t, compared, verifycode.MaxLifetimeAttempts)
}

// Counterexample of newCodeWaitsForCooldown. Two requests for a new code read
// the row when the cooldown is over. Each one writes a code and mails it.
func TestControlPanelVerify_should_mail_one_code_for_two_requests_at_the_same_time(t *testing.T) {
	t.Skip("known gap: two requests for a new code that read the row before one of them writes each write and mail a code. See specs/quint/README.md.")
	e := newCodeAttempts(t)
	before := len(e.mail.Snapshot())
	e.endCooldown()
	held := e.gate.hold("SetControlPanelUserVerificationCode")
	done := e.startHeld(held, func() int { return e.resend(codeRequestHeld) })

	e.resend("")
	close(held.release)
	<-done

	assert.Equal(t, 1, len(e.mail.Snapshot())-before)
}
