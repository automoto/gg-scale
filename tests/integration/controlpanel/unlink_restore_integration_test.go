//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// unlink links the provider account of another person to the user and
// unlinks it. The other person signs in before the unlink, or starts the
// sign-in after it. It returns whether the other person can open the account.
func unlink(t *testing.T, signInFirst bool, end func(t *testing.T, s ssoPanel, owner *http.Client, csrf string, userID int64)) bool {
	t.Helper()
	s := startSSOPanel(t)
	const email = "unlink@example.com"
	userID := createVerifiedUser(t, s.raw, email)
	owner, csrf := s.passwordSession(t, email, userID)
	s.addConnection(t, userID, "google", "g-other")
	s.setGoogleUser("g-other", "other@example.com")
	other := newBrowser(t)
	if signInFirst {
		s.signIn(t, other)
		require.True(t, opensAccountPage(t, other, s.url))
	}
	end(t, s, owner, csrf, userID)
	if !signInFirst {
		s.signIn(t, other)
	}
	return opensAccountPage(t, other, s.url)
}

func pressUnlink(t *testing.T, s ssoPanel, owner *http.Client, csrf string, userID int64) {
	t.Helper()
	resp, body := tfPostForm(t, owner, s.url+accountSSOPath+"/google/unlink",
		url.Values{"_csrf": {csrf}, "current_password": {tfTestPassword}})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Equal(t, 0, s.connections(t, userID))
}

func TestUnlink_should_end_the_session_that_the_unlinked_provider_made(t *testing.T) {
	assert.False(t, unlink(t, true, pressUnlink), "the unlinked provider account still has a session")
}

func TestUnlink_should_delete_the_trusted_devices(t *testing.T) {
	s := startSSOPanel(t)
	userID := createVerifiedUser(t, s.raw, "unlink-device@example.com")
	owner, csrf := s.passwordSession(t, "unlink-device@example.com", userID)
	s.addConnection(t, userID, "google", "g-other")
	_, err := s.raw.Exec(context.Background(),
		`INSERT INTO control_panel_trusted_devices (control_panel_user_id, token_hash, expires_at) VALUES ($1, sha256('device'), now() + interval '1 day')`, userID)
	require.NoError(t, err)

	pressUnlink(t, s, owner, csrf, userID)

	var devices int
	require.NoError(t, s.raw.QueryRow(context.Background(), `SELECT count(*) FROM control_panel_trusted_devices`).Scan(&devices))
	assert.Zero(t, devices)
}

func TestUnlink_control_should_not_open_the_account_when_the_sign_in_starts_after_the_unlink(t *testing.T) {
	assert.False(t, unlink(t, false, pressUnlink))
}

func TestUnlink_control_should_end_the_session_of_the_provider_at_a_password_reset(t *testing.T) {
	assert.False(t, unlink(t, true, func(t *testing.T, s ssoPanel, _ *http.Client, _ string, userID int64) {
		resetPassword(t, s.raw, s.url, userID)
	}))
}

// refusingMailer refuses each mail: at once, or when the request ends, as a mail
// server that does not answer.
type refusingMailer struct {
	waits   atomic.Bool
	entered chan struct{}
	left    chan struct{}
}

func (m *refusingMailer) Send(ctx context.Context, _ mailer.Message) error {
	defer func() { m.left <- struct{}{} }()
	m.entered <- struct{}{}
	if m.waits.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	return assert.AnError
}

func (m *refusingMailer) Close(context.Context) error { return nil }

func restorePanel(t *testing.T, m mailer.Mailer) (string, *pgxpool.Pool) {
	t.Helper()
	pool, raw := startTwoFactorDB(t)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Config: controlpanel.Config{Mount: true, MailFrom: "noreply@test"}, Mailer: m,
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv.URL, raw
}

// oldCodeWorks asks for a new code, which no mail brings, and then types
// the code that the person has.
func oldCodeWorks(t *testing.T, waits bool) bool {
	t.Helper()
	m := &refusingMailer{entered: make(chan struct{}, 8), left: make(chan struct{}, 8)}
	base, raw := restorePanel(t, m)
	code, err := verifycode.GenerateCode()
	require.NoError(t, err)
	userID := createVerifiedUser(t, raw, "restore@example.com")
	// The sign-in sends no mail while the last code is young.
	_, err = raw.Exec(context.Background(),
		`UPDATE control_panel_users SET email_verified_at = NULL, email_verification_last_sent_at = now() WHERE id = $1`, userID)
	require.NoError(t, err)
	c := newBrowser(t)
	resp, _ := tfPostForm(t, c, base+tfLoginPath, loginForm("restore@example.com"))
	require.Equal(t, pathControlPanel+"/verify", resp.Header.Get("Location"))
	salt, err := verifycode.NewSalt()
	require.NoError(t, err)
	_, err = raw.Exec(context.Background(),
		`UPDATE control_panel_users
		 SET email_verification_code_hash = $1, email_verification_salt = $2,
		     email_verification_expires_at = now() + interval '15 minutes',
		     email_verification_last_sent_at = now() - interval '5 minutes'
		 WHERE id = $3`, verifycode.HashCode([]byte(testEmailVerifySigningKey), salt, code), salt, userID)
	require.NoError(t, err)

	m.waits.Store(waits)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+pathControlPanel+"/verify/resend", nil)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if r, err := c.Do(req); err == nil {
			_ = r.Body.Close()
		}
	}()
	waitFor(t, m.entered, "the mail is on its way")
	if waits {
		cancel() // the person closes the page
	}
	waitFor(t, m.left, "the mail failed")
	<-done
	time.Sleep(300 * time.Millisecond)

	tfPostForm(t, c, base+pathControlPanel+"/verify", url.Values{"code": {code}})
	return userVerified(t, raw, userID)
}

func TestRestore_should_keep_the_old_code_when_the_page_is_closed_during_the_mail(t *testing.T) {
	assert.True(t, oldCodeWorks(t, true), "the person has no code that works, and got no mail")
}

func TestRestore_control_should_keep_the_old_code_when_the_mail_server_refuses(t *testing.T) {
	assert.True(t, oldCodeWorks(t, false))
}
