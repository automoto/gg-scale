//go:build integration

// e2e:bucket a

package controlpanel_test

// The session check of each control panel write can wait for the user row, for
// example for a password reset. It must then read the session row after the
// wait. One statement for both reads the session row from before the reset.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
)

// tracers sends each query through some tracers.
type tracers []pgx.QueryTracer

func (ts tracers) TraceQueryStart(ctx context.Context, c *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	for _, tr := range ts {
		ctx = tr.TraceQueryStart(ctx, c, data)
	}
	return ctx
}

func (ts tracers) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// always returns a tracer that holds each request, not only a marked one.
func always(gate *writeGate) armedTracer {
	armed := &atomic.Bool{}
	armed.Store(true)
	return armedTracer{gate: gate, armed: armed}
}

func tracedPool(t *testing.T, raw *pgxpool.Pool, tracer pgx.QueryTracer) *db.Pool {
	t.Helper()
	cfg := raw.Config()
	cfg.ConnConfig.Tracer = tracer
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(p.Close)
	return db.NewPool(p)
}

func waitForRowLock(t *testing.T, raw *pgxpool.Pool) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := raw.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		return err == nil && n > 0
	}, 8*time.Second, 5*time.Millisecond, "no request waits for the user row")
}

// resetToken stores a reset link of the user and returns its form.
func resetToken(t *testing.T, raw *pgxpool.Pool, userID int64, token string) url.Values {
	t.Helper()
	_, err := raw.Exec(context.Background(),
		`INSERT INTO control_panel_password_resets (control_panel_user_id, token_hash, expires_at)
		 VALUES ($1, sha256($2::bytea), now() + interval '1 hour')`, userID, []byte(token))
	require.NoError(t, err)
	return url.Values{"token": {token}, "password": {newTestPassword}}
}

// post sends a form and returns the status, for use in a goroutine.
func post(c *http.Client, rawURL string, form url.Values) (int, error) {
	resp, err := c.PostForm(rawURL, form)
	if err != nil {
		return 0, err
	}
	return resp.StatusCode, resp.Body.Close()
}

// linkAgainstReset links the provider account of another person, who has a
// session from the old password. It returns whether that provider account
// opens the user after the reset.
func linkAgainstReset(t *testing.T, during bool) bool {
	t.Helper()
	gate := newQueryGate("name: RevokeAllControlPanelSessionsForUser")
	raw := (*pgxpool.Pool)(nil)
	s := startSSOPanelWith(t, func(d *controlpanel.Deps) {
		var name string
		require.NoError(t, d.Pool.BootstrapQ(context.Background(), func(tx pgx.Tx) error {
			return tx.QueryRow(context.Background(), `SELECT current_database()`).Scan(&name)
		}))
		dsn, err := sharedPostgres()
		require.NoError(t, err)
		raw, err = pgxpool.New(context.Background(), dsnForDatabase(t, dsn, name))
		require.NoError(t, err)
		t.Cleanup(raw.Close)
		d.Pool = tracedPool(t, raw, always(gate))
	})
	t.Cleanup(gate.open)
	const email = "victim@example.com"
	userID := createVerifiedUser(t, s.raw, email)
	other, csrf := s.passwordSession(t, email, userID)
	s.setGoogleUser("g-other", "other@example.com")
	resp, body := tfPostForm(t, other, s.url+accountSSOPath+"/google/link",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	resp, _ = browserGet(t, other, resp.Header.Get("Location"))
	callback := resp.Header.Get("Location")

	reset := resetToken(t, s.raw, userID, "reset-token")
	resetDone := make(chan int, 1)
	go func() {
		code, _ := post(newBrowserNoT(), s.url+pathControlPanel+"/reset-password", reset)
		resetDone <- code
	}()
	waitFor(t, gate.reached, "the reset has the user row and did not end the sessions yet")
	linkDone := make(chan struct{})
	link := func() {
		defer close(linkDone)
		if r, err := other.Get(callback); err == nil {
			_ = r.Body.Close()
		}
	}
	if during {
		go link()
		waitForRowLock(t, s.raw)
	}
	gate.open()
	require.Equal(t, http.StatusOK, <-resetDone, "the reset must work")
	if !during {
		link()
	}
	<-linkDone
	require.False(t, opensAccountPage(t, other, s.url), "the reset ended the session of the other person")

	browser := newBrowser(t)
	s.signIn(t, browser)
	return opensAccountPage(t, browser, s.url)
}

func newBrowserNoT() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func TestEndedSession_should_not_link_a_provider_when_the_check_waits_for_a_reset(t *testing.T) {
	assert.False(t, linkAgainstReset(t, true), "the provider account of the other person opens the user after the reset")
}

// Control: the callback starts after the reset ended.
func TestEndedSession_control_should_not_link_a_provider_after_the_reset(t *testing.T) {
	assert.False(t, linkAgainstReset(t, false))
}

// turnOffAgainstReset turns two-factor off with the old password and a
// correct code. The last transaction of the turn-off starts while the reset
// has the user row, or after the reset.
func turnOffAgainstReset(t *testing.T, during bool) bool {
	t.Helper()
	const email = "two-factor@example.com"
	_, raw := startTwoFactorDB(t)
	turnOff := newGuardGate("name: ResetControlPanelTOTPAttempts")
	reset := newQueryGate("name: RevokeAllControlPanelSessionsForUser")
	// startGatedControlPanel makes its own database, so the two gates share it.
	srv, raw, cipher := gatedPanel(t, raw, tracers{turnOff, always(reset)})
	t.Cleanup(turnOff.open)
	t.Cleanup(reset.open)
	userID := createVerifiedUser(t, raw, email)
	other := signedInBrowser(t, srv, email)
	secret := enrollTwoFactor(t, raw, cipher, userID, email)
	form := url.Values{"_csrf": {pageCSRF(t, other, srv)}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}}
	turnOffDone := make(chan error, 1)
	go func() { turnOffDone <- postFormHeld(other, srv+twoFactorDisablePath, form) }()
	waitFor(t, turnOff.reached, "the password and the code are compared")

	resetForm := resetToken(t, raw, userID, "reset-token")
	resetDone := make(chan int, 1)
	go func() {
		code, _ := post(newBrowserNoT(), srv+pathControlPanel+"/reset-password", resetForm)
		resetDone <- code
	}()
	waitFor(t, reset.reached, "the reset has the user row and did not end the sessions yet")
	if during {
		turnOff.open()
		waitForRowLock(t, raw)
	}
	reset.open()
	require.Equal(t, http.StatusOK, <-resetDone, "the reset must work")
	turnOff.open()
	require.NoError(t, <-turnOffDone)
	_, on, _ := storedTwoFactor(t, raw, cipher, userID)
	return on
}

func TestEndedSession_should_keep_two_factor_on_when_the_check_of_a_turn_off_waits_for_a_reset(t *testing.T) {
	assert.True(t, turnOffAgainstReset(t, true), "an ended session turned two-factor off after the reset")
}

// Control: the last transaction of the turn-off starts after the reset.
func TestEndedSession_control_should_keep_two_factor_on_when_the_check_starts_after_the_reset(t *testing.T) {
	assert.True(t, turnOffAgainstReset(t, false))
}

// lateInvites runs normal requests with no gate: the other person sends
// invites with the old session while the owner resets the password. The reset
// and each invite write their audit row while they have the user row, so the
// order of the audit ids is the order of the transactions. It returns the
// number of rounds in which an invite of the ended session came after the
// reset.
func lateInvites(t *testing.T, rounds, senders int) int {
	t.Helper()
	p := newTokenPanel(t, false)
	late := 0
	for round := range rounds {
		c, csrf, userID := p.member(t, fmt.Sprintf("owner-%d@example.com", round), "owner")
		reset := resetToken(t, p.raw, userID, fmt.Sprintf("token-%d", round))
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for sender := range senders {
			wg.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					code, err := post(c, teamInviteURL(p.srv.URL, p.tenantID), url.Values{
						"_csrf": {csrf}, "role": {"tenant_admin"},
						"email": {fmt.Sprintf("%d-%d-%d@example.com", round, sender, i)},
					})
					if err != nil || code != http.StatusSeeOther {
						return
					}
				}
			})
		}
		time.Sleep(60 * time.Millisecond)
		code, err := post(newBrowserNoT(), p.srv.URL+pathControlPanel+"/reset-password", reset)
		time.Sleep(60 * time.Millisecond)
		close(stop)
		wg.Wait()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		n := scalarOf(t, p.raw, `SELECT count(*) FROM platform_audit_log
			WHERE actor_user_id = $1 AND action = 'control_panel.invite.create'
			  AND id > (SELECT id FROM platform_audit_log WHERE actor_user_id = $1 AND action = 'control_panel.password_reset')`, userID)
		if n > 0 {
			late++
		}
	}
	return late
}

func TestEndedSession_race_should_accept_no_write_of_the_old_session_after_a_reset(t *testing.T) {
	const rounds = 20
	late := lateInvites(t, rounds, 8)
	t.Logf("rounds with a write of the ended session after the reset: %d of %d", late, rounds)
	assert.Equal(t, 0, late)
}
