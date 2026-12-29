//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/mailer"
)

func sentMessages(t *testing.T, rec *mailer.Recorder, want int) []mailer.Message {
	t.Helper()
	sent := rec.Snapshot()
	require.Len(t, sent, want)
	return sent
}

// resetLinkFromBody pulls the reset-password path (with token) out of an
// email body.
func resetLinkFromBody(t *testing.T, body, marker string) string {
	t.Helper()
	i := strings.Index(body, marker)
	require.GreaterOrEqual(t, i, 0, "email should contain the reset link: %q", body)
	rest := body[i:]
	end := strings.IndexAny(rest, " \n\r\t")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

func tokenFromLink(t *testing.T, link string) string {
	t.Helper()
	parts := strings.SplitN(link, "token=", 2)
	require.Len(t, parts, 2)
	return parts[1]
}

func TestForgotPassword_control_panel_full_flow(t *testing.T) {
	c := startCluster(t)
	seedControlPanelUser(t, c, "cp-reset@example.com", "old-password-123", false)
	// Allow-all limiter: the flow makes many back-to-back login/reset calls
	// and per-IP throttling is not part of its assertions.
	srv, rec := newControlPanelAndPlayerServerWithLimiter(t, c, controlpanel.Config{
		Mount:    true,
		BaseURL:  "http://app.example.test",
		MailFrom: "no-reply@example.test",
	}, branchAllowAllLimiter{})

	// The login page offers the flow.
	resp, err := http.Get(srv.URL + "/v1/control-panel/login")
	require.NoError(t, err)
	loginBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Contains(t, string(loginBody), "/v1/control-panel/forgot-password")

	// Establish a session that the reset must revoke.
	oldCookie, _ := controlPanelLoginCookieAndCSRF(t, srv.URL, "cp-reset@example.com", "old-password-123")

	// Request a reset. The response never says whether the account exists.
	resp, err = http.PostForm(srv.URL+"/v1/control-panel/forgot-password",
		url.Values{"email": {"cp-reset@example.com"}})
	require.NoError(t, err)
	knownBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(knownBody), "If an account matches")
	sent := sentMessages(t, rec, 1)
	linkOne := resetLinkFromBody(t, sent[0].Body, "/v1/control-panel/reset-password")

	// Unknown email: identical response, no email.
	resp, err = http.PostForm(srv.URL+"/v1/control-panel/forgot-password",
		url.Values{"email": {"nobody@example.com"}})
	require.NoError(t, err)
	unknownBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(knownBody), string(unknownBody), "responses must not reveal account existence")
	assert.Len(t, rec.Snapshot(), 1)

	// Oversized address (past the RFC 5321 254-byte cap): same constant
	// response, and no delivery work is started or enqueued for it.
	oversized := strings.Repeat("a", 300) + "@example.com"
	resp, err = http.PostForm(srv.URL+"/v1/control-panel/forgot-password",
		url.Values{"email": {oversized}})
	require.NoError(t, err)
	oversizedBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(knownBody), string(oversizedBody))
	assert.Len(t, rec.Snapshot(), 1, "an oversized address must not start delivery work")

	// A second request mints a second, independent link.
	resp, err = http.PostForm(srv.URL+"/v1/control-panel/forgot-password",
		url.Values{"email": {"cp-reset@example.com"}})
	require.NoError(t, err)
	resp.Body.Close()
	sent = sentMessages(t, rec, 2)
	linkTwo := resetLinkFromBody(t, sent[1].Body, "/v1/control-panel/reset-password")
	tokenTwo := tokenFromLink(t, linkTwo)

	// The reset form renders for a valid link.
	resp, err = http.Get(srv.URL + linkTwo)
	require.NoError(t, err)
	formBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(formBody))

	// A rejected password (over bcrypt's 72-byte limit) must not burn the link.
	resp, err = http.PostForm(srv.URL+"/v1/control-panel/reset-password",
		url.Values{"token": {tokenTwo}, "password": {strings.Repeat("x", 80)}})
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)

	// The same link still works with a valid password.
	resp, err = http.PostForm(srv.URL+"/v1/control-panel/reset-password",
		url.Values{"token": {tokenTwo}, "password": {"brand-new-password-1"}})
	require.NoError(t, err)
	doneBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(doneBody))

	// Old password fails, new password works.
	form := url.Values{"email": {"cp-reset@example.com"}, "password": {"old-password-123"}}
	resp, err = noRedirectClient().PostForm(srv.URL+"/v1/control-panel/login", form)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	controlPanelLoginCookieAndCSRF(t, srv.URL, "cp-reset@example.com", "brand-new-password-1")

	// The pre-reset session is dead.
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/control-panel", nil)
	require.NoError(t, err)
	req.AddCookie(oldCookie)
	resp, err = noRedirectClient().Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode, "old session must be revoked after reset")

	// The consumed token is single-use.
	resp, err = http.PostForm(srv.URL+"/v1/control-panel/reset-password",
		url.Values{"token": {tokenTwo}, "password": {"another-password-abc"}})
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusGone, resp.StatusCode, "a used token must be rejected")

	// The OTHER outstanding link died with the reset: an attacker holding an
	// older email cannot reset the new password.
	resp, err = http.PostForm(srv.URL+"/v1/control-panel/reset-password",
		url.Values{"token": {tokenFromLink(t, linkOne)}, "password": {"attacker-password-99"}})
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusGone, resp.StatusCode, "outstanding links must be invalidated by a reset")
}

func TestControlPanelReset_revokes_trusted_devices(t *testing.T) {
	c := startCluster(t)
	userID := seedControlPanelUser(t, c, "cp-td@example.com", "old-password-123", false)
	srv, rec := newControlPanelAndPlayerServerWithLimiter(t, c, controlpanel.Config{
		Mount:    true,
		BaseURL:  "http://app.example.test",
		MailFrom: "no-reply@example.test",
	}, branchAllowAllLimiter{})

	// A remembered device that must stop skipping 2FA once the password resets.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO control_panel_trusted_devices (control_panel_user_id, token_hash, expires_at)
		 VALUES ($1, $2, now() + interval '30 days')`, userID, []byte("cp-trusted-hash"))
	require.NoError(t, err)

	resp, err := http.PostForm(srv.URL+"/v1/control-panel/forgot-password",
		url.Values{"email": {"cp-td@example.com"}})
	require.NoError(t, err)
	resp.Body.Close()
	sent := sentMessages(t, rec, 1)
	token := tokenFromLink(t, resetLinkFromBody(t, sent[0].Body, "/v1/control-panel/reset-password"))

	resp, err = http.PostForm(srv.URL+"/v1/control-panel/reset-password",
		url.Values{"token": {token}, "password": {"brand-new-password-1"}})
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var n int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_trusted_devices WHERE control_panel_user_id = $1`, userID).Scan(&n))
	assert.Zero(t, n, "a password reset must revoke remembered 2FA devices")
}

func TestPlayerAccountReset_revokes_trusted_devices(t *testing.T) {
	c := startCluster(t)
	srv, rec := newControlPanelAndPlayerServerWithLimiter(t, c, controlpanel.Config{
		Mount:    true,
		BaseURL:  "http://app.example.test",
		MailFrom: "no-reply@example.test",
	}, branchAllowAllLimiter{})
	seedVerifiedPlayerAccount(t, c, "acct-td@example.com", "old-account-pass1")

	var accountID string
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT id::text FROM player_accounts WHERE email = $1`, "acct-td@example.com").Scan(&accountID))
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO player_account_trusted_devices (player_account_id, token_hash, expires_at)
		 VALUES ($1::uuid, $2, now() + interval '30 days')`, accountID, []byte("pa-trusted-hash"))
	require.NoError(t, err)

	account := playerAccountClient(t, srv.URL, "acct-td@example.com", "old-account-pass1")
	status, forgotPage := getPage(t, account, srv.URL+"/v1/players/account/forgot-password")
	require.Equal(t, http.StatusOK, status)
	csrf := extractCSRFFromForm(t, forgotPage)
	status, _ = postAccountForm(t, account, srv.URL+"/v1/players/account/forgot-password",
		url.Values{"_csrf": {csrf}, "email": {"acct-td@example.com"}})
	require.Equal(t, http.StatusOK, status)
	sent := sentMessages(t, rec, 1)
	link := resetLinkFromBody(t, sent[0].Body, "/v1/players/account/reset-password")
	token := tokenFromLink(t, link)

	status, formPage := getPage(t, account, srv.URL+link)
	require.Equal(t, http.StatusOK, status, formPage)
	resetCSRF := extractCSRFFromForm(t, formPage)
	status, done := postAccountForm(t, account, srv.URL+"/v1/players/account/reset-password",
		url.Values{"_csrf": {resetCSRF}, "token": {token}, "password": {"new-account-pass1"}})
	require.Equal(t, http.StatusOK, status, done)

	var n int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM player_account_trusted_devices WHERE player_account_id = $1::uuid`, accountID).Scan(&n))
	assert.Zero(t, n, "a password reset must revoke remembered 2FA devices")
}

func TestForgotPassword_player_account_full_flow(t *testing.T) {
	c := startCluster(t)
	// Allow-all limiter: the flow makes several back-to-back login/reset
	// calls and per-IP throttling is not part of its assertions.
	srv, rec := newControlPanelAndPlayerServerWithLimiter(t, c, controlpanel.Config{
		Mount:    true,
		BaseURL:  "http://app.example.test",
		MailFrom: "no-reply@example.test",
	}, branchAllowAllLimiter{})

	seedVerifiedPlayerAccount(t, c, "player-reset@example.com", "old-account-pass1")

	// Session that the reset must invalidate.
	account := playerAccountClient(t, srv.URL, "player-reset@example.com", "old-account-pass1")

	// The login page offers the flow.
	status, loginPage := getPage(t, account, srv.URL+"/v1/players/account/login")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, loginPage, "/v1/players/account/forgot-password")

	// Request two resets (CSRF form flow): the older link must die when the
	// newer one is used.
	status, forgotPage := getPage(t, account, srv.URL+"/v1/players/account/forgot-password")
	require.Equal(t, http.StatusOK, status)
	csrf := extractCSRFFromForm(t, forgotPage)
	status, knownBody := postAccountForm(t, account, srv.URL+"/v1/players/account/forgot-password",
		url.Values{"_csrf": {csrf}, "email": {"player-reset@example.com"}})
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, knownBody, "If an account matches")
	sent := sentMessages(t, rec, 1)
	linkOne := resetLinkFromBody(t, sent[0].Body, "/v1/players/account/reset-password")

	// Unknown email: same response, no email.
	status, unknownBody := postAccountForm(t, account, srv.URL+"/v1/players/account/forgot-password",
		url.Values{"_csrf": {csrf}, "email": {"nobody@example.com"}})
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, knownBody, unknownBody)
	assert.Len(t, rec.Snapshot(), 1)

	status, _ = postAccountForm(t, account, srv.URL+"/v1/players/account/forgot-password",
		url.Values{"_csrf": {csrf}, "email": {"player-reset@example.com"}})
	require.Equal(t, http.StatusOK, status)
	sent = sentMessages(t, rec, 2)
	linkTwo := resetLinkFromBody(t, sent[1].Body, "/v1/players/account/reset-password")
	tokenTwo := tokenFromLink(t, linkTwo)

	// Follow the newer link, set a new password.
	status, formPage := getPage(t, account, srv.URL+linkTwo)
	require.Equal(t, http.StatusOK, status, formPage)
	resetCSRF := extractCSRFFromForm(t, formPage)
	status, doneBody := postAccountForm(t, account, srv.URL+"/v1/players/account/reset-password",
		url.Values{"_csrf": {resetCSRF}, "token": {tokenTwo}, "password": {"new-account-pass1"}})
	require.Equal(t, http.StatusOK, status, doneBody)

	// Old session is dead: account home bounces to login.
	status, _ = getPage(t, account, srv.URL+"/v1/players/account/")
	assert.Equal(t, http.StatusSeeOther, status, "old account session must be invalidated")

	// Old password fails, new password works.
	status, _ = getPage(t, account, srv.URL+"/v1/players/account/login")
	require.Equal(t, http.StatusOK, status)
	playerAccountClient(t, srv.URL, "player-reset@example.com", "new-account-pass1")

	// The consumed token is single-use, and the older outstanding link died
	// with the reset.
	status, _ = postAccountForm(t, account, srv.URL+"/v1/players/account/reset-password",
		url.Values{"_csrf": {resetCSRF}, "token": {tokenTwo}, "password": {"yet-another-pass1"}})
	assert.Equal(t, http.StatusGone, status)
	status, _ = postAccountForm(t, account, srv.URL+"/v1/players/account/reset-password",
		url.Values{"_csrf": {resetCSRF}, "token": {tokenFromLink(t, linkOne)}, "password": {"attacker-pass-99"}})
	assert.Equal(t, http.StatusGone, status, "outstanding links must be invalidated by a reset")
}

// riverClockAt is a River clock that stays at one time, so the requests of a
// test fall in one unique period of the job.
type riverClockAt time.Time

func (c riverClockAt) Now() time.Time { return time.Time(c) }

func (c riverClockAt) NowOrNil() *time.Time {
	t := time.Time(c)
	return &t
}

// passwordResetQueue sends forgot-password mail through River, as
// cmd/ggscale-server does.
type passwordResetQueue struct {
	client *river.Client[pgx.Tx]
	events <-chan *river.Event
}

func startPasswordResetQueue(t *testing.T, c *cluster, m mailer.Mailer, baseURL string) *passwordResetQueue {
	t.Helper()
	workers := river.NewWorkers()
	river.AddWorker(workers, jobs.NewPasswordResetEmailWorker(jobs.PasswordResetDeps{
		Pool:     db.NewPool(c.appPool),
		Mailer:   m,
		MailFrom: "no-reply@example.test",
		BaseURL:  baseURL,
	}))
	client, err := river.NewClient(riverpgxv5.New(c.appPool), &river.Config{
		TestOnly: true,
		Test:     river.TestConfig{Time: riverClockAt(time.Now())},
		Workers:  workers,
		Queues:   map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 1}},
	})
	require.NoError(t, err)
	events, cancel := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	t.Cleanup(cancel)
	require.NoError(t, client.Start(context.Background()))
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = client.Stop(stopCtx)
	})
	return &passwordResetQueue{client: client, events: events}
}

// enqueue inserts the job as the server does.
func (q *passwordResetQueue) enqueue(ctx context.Context, surface, email string) error {
	_, err := q.client.Insert(ctx, jobs.PasswordResetEmailArgs{Surface: surface, Email: email},
		jobs.PasswordResetInsertOpts(15*time.Minute))
	return err
}

// waitForJobs waits until each forgot-password job in the table has run.
func (q *passwordResetQueue) waitForJobs(t *testing.T, c *cluster) {
	t.Helper()
	var n int
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT count(*) FROM river_job WHERE kind = $1`, jobs.PasswordResetEmailKind).Scan(&n))
	for range n {
		select {
		case ev := <-q.events:
			require.Equal(t, river.EventKindJobCompleted, ev.Kind, "state=%s errors=%v", ev.Job.State, ev.Job.Errors)
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for a forgot-password job")
		}
	}
}

// newPasswordResetQueueServer starts the control panel and the player site
// with forgot-password mail sent through River.
func newPasswordResetQueueServer(t *testing.T, c *cluster) (string, *mailer.Recorder, *passwordResetQueue) {
	t.Helper()
	cfg := controlpanel.Config{Mount: true, BaseURL: "http://app.example.test", MailFrom: "no-reply@example.test"}
	var queue *passwordResetQueue
	srv, rec := newControlPanelAndPlayerServerWithDeps(t, c, cfg, branchAllowAllLimiter{}, func(d *httpapi.Deps) {
		queue = startPasswordResetQueue(t, c, d.Mailer, cfg.BaseURL)
		d.EnqueuePasswordReset = queue.enqueue
	})
	return srv.URL, rec, queue
}

// One address gets one forgot-password mail in an interval, also when a request
// writes the address in other letter case.
func TestForgotPassword_should_mail_a_control_panel_user_once_for_two_requests_in_an_interval(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedControlPanelUser(t, c, "cp-flood@example.com", "old-password-123", false)
	baseURL, rec, queue := newPasswordResetQueueServer(t, c)

	// Act
	for _, email := range []string{"cp-flood@example.com", "CP-Flood@Example.com"} {
		resp, err := http.PostForm(baseURL+"/v1/control-panel/forgot-password", url.Values{"email": {email}})
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	queue.waitForJobs(t, c)

	// Assert
	assert.Len(t, rec.Snapshot(), 1)
}

func TestForgotPassword_should_mail_a_player_account_once_for_two_requests_in_an_interval(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedVerifiedPlayerAccount(t, c, "player-flood@example.com", "old-account-pass1")
	baseURL, rec, queue := newPasswordResetQueueServer(t, c)
	client := jarClient(t)
	status, page := getPage(t, client, baseURL+"/v1/players/account/forgot-password")
	require.Equal(t, http.StatusOK, status)
	csrf := extractCSRFFromForm(t, page)

	// Act
	for _, email := range []string{"player-flood@example.com", "Player-Flood@Example.com"} {
		status, body := postAccountForm(t, client, baseURL+"/v1/players/account/forgot-password",
			url.Values{"_csrf": {csrf}, "email": {email}})
		require.Equal(t, http.StatusOK, status, body)
	}
	queue.waitForJobs(t, c)

	// Assert
	assert.Len(t, rec.Snapshot(), 1)
}

// Only the job has the limit of one mail in an interval, so a queue that fails
// must not lead to a direct mail.
func TestForgotPassword_should_send_no_mail_when_the_queue_fails(t *testing.T) {
	c := startCluster(t)
	seedControlPanelUser(t, c, "cp-queue@example.com", "old-password-123", false)
	seedVerifiedPlayerAccount(t, c, "player-queue@example.com", "old-account-pass1")
	cfg := controlpanel.Config{Mount: true, BaseURL: "http://app.example.test", MailFrom: "no-reply@example.test"}
	srv, rec := newControlPanelAndPlayerServerWithDeps(t, c, cfg, branchAllowAllLimiter{}, func(d *httpapi.Deps) {
		d.EnqueuePasswordReset = func(context.Context, string, string) error { return context.DeadlineExceeded }
	})
	client := jarClient(t)
	_, page := getPage(t, client, srv.URL+"/v1/players/account/forgot-password")

	resp, err := http.PostForm(srv.URL+"/v1/control-panel/forgot-password", url.Values{"email": {"cp-queue@example.com"}})
	require.NoError(t, err)
	resp.Body.Close()
	status, _ := postAccountForm(t, client, srv.URL+"/v1/players/account/forgot-password",
		url.Values{"_csrf": {extractCSRFFromForm(t, page)}, "email": {"player-queue@example.com"}})

	assert.Equal(t, []int{http.StatusOK, http.StatusOK}, []int{resp.StatusCode, status})
	assert.Never(t, func() bool { return len(rec.Snapshot()) > 0 }, time.Second, 50*time.Millisecond)
}
