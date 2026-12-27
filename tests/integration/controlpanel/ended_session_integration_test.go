//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"net/http"
	"net/url"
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

func scalarOf(t *testing.T, raw *pgxpool.Pool, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, raw.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

// linksAfterReset links a provider account while the owner of the panel
// account resets the password. It returns the number of links after both.
func linksAfterReset(t *testing.T, resetFirst bool) int {
	t.Helper()
	gate := newQueryGate("name: LockLiveControlPanelSession")
	var hold atomic.Bool
	s := startSSOPanelWith(t, func(d *controlpanel.Deps) {
		var name string
		require.NoError(t, d.Pool.BootstrapQ(context.Background(), func(tx pgx.Tx) error {
			return tx.QueryRow(context.Background(), `SELECT current_database()`).Scan(&name)
		}))
		dsn, err := sharedPostgres()
		require.NoError(t, err)
		cfg, err := pgxpool.ParseConfig(dsnForDatabase(t, dsn, name))
		require.NoError(t, err)
		cfg.ConnConfig.Tracer = armedTracer{gate: gate, armed: &hold}
		app, err := pgxpool.NewWithConfig(context.Background(), cfg)
		require.NoError(t, err)
		t.Cleanup(app.Close)
		d.Pool = db.NewPool(app)
	})
	t.Cleanup(gate.open)
	const email = "victim@example.com"
	userID := createVerifiedUser(t, s.raw, email)
	attacker, csrf := s.passwordSession(t, email, userID)
	s.setGoogleUser("g-attacker", "attacker@example.com")
	resp, body := tfPostForm(t, attacker, s.url+accountSSOPath+"/google/link", url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	resp, _ = browserGet(t, attacker, resp.Header.Get("Location"))
	callback := resp.Header.Get("Location")

	if resetFirst {
		resetPassword(t, s.raw, s.url, userID)
		browserGet(t, attacker, callback)
		return s.connections(t, userID)
	}
	hold.Store(true)
	done := make(chan error, 1)
	go func() {
		r, err := attacker.Get(callback)
		if err == nil {
			err = r.Body.Close()
		}
		done <- err
	}()
	waitFor(t, gate.reached, "the callback is past the session check")
	hold.Store(false)
	resetPassword(t, s.raw, s.url, userID)
	gate.open()
	require.NoError(t, <-done)
	return s.connections(t, userID)
}

// armedTracer marks each query for gate while armed is true.
type armedTracer struct {
	gate  *writeGate
	armed *atomic.Bool
}

func (a armedTracer) TraceQueryStart(ctx context.Context, c *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if a.armed.Load() {
		return a.gate.TraceQueryStart(context.WithValue(ctx, heldRequestKey{}, true), c, data)
	}
	return ctx
}

func TestControlPanelSSOLink_should_not_be_made_when_a_password_reset_ends_the_session(t *testing.T) {
	assert.Equal(t, 0, linksAfterReset(t, false))
}

func TestControlPanelSSOLink_control_should_be_refused_after_the_password_reset(t *testing.T) {
	assert.Equal(t, 0, linksAfterReset(t, true))
}

// twoFactorRowsAfter turns two-factor off with the old password while the
// owner resets the password. It returns the number of two-factor rows.
func twoFactorRowsAfter(t *testing.T, resetFirst bool) int64 {
	t.Helper()
	const email = "two-factor@example.com"
	gate := newGuardGate("name: SetControlPanelTOTPLastUsedStep")
	srv, raw, cipher := startGatedControlPanel(t, gate)
	userID := createVerifiedUser(t, raw, email)
	attacker := signedInBrowser(t, srv.URL, email)
	secret := enrollTwoFactor(t, raw, cipher, userID, email)
	form := url.Values{"_csrf": {pageCSRF(t, attacker, srv.URL)}, "current_password": {tfTestPassword}, "code": {totpNow(t, secret)}}
	target := srv.URL + pathControlPanel + "/account/2fa/disable"
	if resetFirst {
		resetPassword(t, raw, srv.URL, userID)
		tfPostForm(t, attacker, target, form)
	} else {
		done := make(chan error, 1)
		go func() { done <- postFormHeld(attacker, target, form) }()
		waitFor(t, gate.reached, "the password and the code are compared")
		resetPassword(t, raw, srv.URL, userID)
		gate.open()
		require.NoError(t, <-done)
	}
	return scalarOf(t, raw, `SELECT count(*) FROM control_panel_user_totp WHERE control_panel_user_id = $1`, userID)
}

func TestControlPanelTwoFactor_should_stay_on_when_a_reset_ends_an_open_disable(t *testing.T) {
	assert.Equal(t, int64(1), twoFactorRowsAfter(t, false))
}

func TestControlPanelTwoFactor_control_should_stay_on_when_the_disable_comes_after_the_reset(t *testing.T) {
	assert.Equal(t, int64(1), twoFactorRowsAfter(t, true))
}

func (a armedTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "timeout", what)
	}
}
