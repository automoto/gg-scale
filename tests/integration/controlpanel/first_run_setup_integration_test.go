//go:build integration

// e2e:bucket a

package controlpanel_test

// Replays of specs/quint/first_run_setup.qnt against the real setup handler:
// two app hosts on one database, each with its own bootstrap token.

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
)

const setupTestPassword = "first-run-setup-password"

// newSetupHost mounts the control panel of one app host whose first-run
// token is token.
func newSetupHost(t *testing.T, pool *db.Pool, token string) *httptest.Server {
	t.Helper()
	return newSetupHostWith(t, pool, controlpanel.NewBootstrap(token, ""))
}

// newSetupHostWith mounts the control panel of one app host with bootstrap.
func newSetupHostWith(t *testing.T, pool *db.Pool, bootstrap *controlpanel.Bootstrap) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	credCipher, err := secretseal.Load(ctx, plainStore(t, pool), "")
	require.NoError(t, err)

	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, RBAC: authorizer,
		CredentialCipher: credCipher,
		Bootstrap:        bootstrap,
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv
}

// postSetup sends the last setup form and returns the status code. It runs
// in a goroutine too, so it reports an error in place of a failed test.
func postSetup(base, token, email string) (int, error) {
	form := url.Values{"bootstrap_token": {token}, "email": {email}, "password": {setupTestPassword}}
	return sendSetupRequest(30*time.Second, base, "/setup", form)
}

// sendSetupRequest sends a GET to path with no form, or a POST with form,
// and returns the status code.
func sendSetupRequest(timeout time.Duration, base, path string, form url.Values) (int, error) {
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var resp *http.Response
	var err error
	if form == nil {
		resp, err = client.Get(base + pathControlPanel + path)
	} else {
		resp, err = client.PostForm(base+pathControlPanel+path, form)
	}
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// setupRoutes are the routes of the setup flow, with the form of host B.
func setupRoutes() []struct {
	name string
	path string
	form url.Values
} {
	return []struct {
		name string
		path string
		form url.Values
	}{
		{name: "token page", path: "/setup"},
		{name: "token check and admin form", path: "/setup/token", form: url.Values{"bootstrap_token": {"token-of-host-b"}}},
		{name: "admin create", path: "/setup", form: url.Values{
			"bootstrap_token": {"token-of-host-b"}, "email": {"second-admin@example.com"}, "password": {setupTestPassword},
		}},
	}
}

func TestFirstRunSetup_should_stop_the_offer_on_another_host_once_an_admin_exists(t *testing.T) {
	for _, route := range setupRoutes() {
		t.Run(route.name, func(t *testing.T) {
			pool, _ := startTwoFactorDB(t)
			hostA := newSetupHost(t, pool, "token-of-host-a")
			hostB := newSetupHost(t, pool, "token-of-host-b")
			status, err := postSetup(hostA.URL, "token-of-host-a", "first-admin@example.com")
			require.NoError(t, err)
			require.Equal(t, http.StatusSeeOther, status)

			status, err = sendSetupRequest(30*time.Second, hostB.URL, route.path, route.form)
			require.NoError(t, err)

			assert.Equal(t, http.StatusGone, status)
		})
	}
}

// lockUsersTable holds an ACCESS EXCLUSIVE lock on control_panel_users until
// the test ends or until the returned function runs, so that any query of
// that table waits.
func lockUsersTable(t *testing.T, raw *pgxpool.Pool) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := raw.Begin(ctx)
	require.NoError(t, err)
	release = func() { _ = tx.Rollback(context.Background()) }
	t.Cleanup(release)
	_, err = tx.Exec(ctx, `LOCK TABLE control_panel_users IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	return release
}

func TestFirstRunSetup_should_make_no_query_on_a_host_with_no_offer(t *testing.T) {
	for _, route := range setupRoutes() {
		t.Run(route.name, func(t *testing.T) {
			pool, raw := startTwoFactorDB(t)
			host := newSetupHostWith(t, pool, controlpanel.DisabledBootstrap())
			lockUsersTable(t, raw)

			status, err := sendSetupRequest(5*time.Second, host.URL, route.path, route.form)
			require.NoError(t, err, "the request waited for the locked users table")

			assert.Equal(t, http.StatusGone, status)
		})
	}
}

// Control for the test above: a host that offers setup reads the users
// table, so the same lock holds its request.
func TestFirstRunSetup_should_read_the_users_on_a_host_that_offers_setup(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	host := newSetupHost(t, pool, "token-of-host-b")
	release := lockUsersTable(t, raw)
	done := make(chan setupResult, 1)
	go func() {
		status, err := sendSetupRequest(30*time.Second, host.URL, "/setup", nil)
		done <- setupResult{status: status, err: err}
	}()
	early := waitForLockWaiterOrDone(t, raw, done)
	require.Nil(t, early, "the request ended without a wait for the users table")

	release()
	res := receiveWithin(t, done, "the end of the request after the lock release")
	require.NoError(t, res.err)

	assert.Equal(t, http.StatusOK, res.status)
}

func TestFirstRunSetup_should_work_as_before_when_no_admin_exists(t *testing.T) {
	pool, _ := startTwoFactorDB(t)
	host := newSetupHost(t, pool, "token-of-host-b")
	routes := setupRoutes()
	status, err := sendSetupRequest(30*time.Second, host.URL, routes[0].path, routes[0].form)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	status, err = sendSetupRequest(30*time.Second, host.URL, routes[1].path, routes[1].form)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	status, err = sendSetupRequest(30*time.Second, host.URL, routes[2].path, routes[2].form)
	require.NoError(t, err)

	assert.Equal(t, http.StatusSeeOther, status)
}

type setupResult struct {
	status int
	err    error
}

func postSetupAsync(base, token, email string) <-chan setupResult {
	done := make(chan setupResult, 1)
	go func() {
		status, err := postSetup(base, token, email)
		done <- setupResult{status: status, err: err}
	}()
	return done
}

// waitForLockWaiters waits until n backends of this test database wait for
// a lock.
func waitForLockWaiters(t *testing.T, raw *pgxpool.Pool, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting int
		err := raw.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		return err == nil && waiting >= n
	}, 10*time.Second, 20*time.Millisecond, "expected %d backends to wait for a lock", n)
}

func countPlatformAdmins(t *testing.T, raw *pgxpool.Pool) int {
	t.Helper()
	var admins int
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT count(*) FROM control_panel_users WHERE is_platform_admin`).Scan(&admins))
	return admins
}

func TestFirstRunSetup_should_make_one_platform_admin_when_two_hosts_set_up_at_once(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	hostA := newSetupHost(t, pool, "token-of-host-a")
	hostB := newSetupHost(t, pool, "token-of-host-b")
	ctx := context.Background()

	// Arrange: hold the policy table. The setup transaction of host A then
	// stops at the grant of the role, after the insert of its user and
	// before its commit.
	blocker, err := raw.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	_, err = blocker.Exec(ctx, `LOCK TABLE casbin_rule IN EXCLUSIVE MODE`)
	require.NoError(t, err)
	first := postSetupAsync(hostA.URL, "token-of-host-a", "first-admin@example.com")
	waitForLockWaiters(t, raw, 1)
	second := postSetupAsync(hostB.URL, "token-of-host-b", "second-admin@example.com")
	waitForLockWaiters(t, raw, 2)

	// Act: let both transactions go on.
	require.NoError(t, blocker.Commit(ctx))
	firstResult, secondResult := <-first, <-second
	require.NoError(t, firstResult.err)
	require.NoError(t, secondResult.err)

	// Assert
	assert.Equal(t, 1, countPlatformAdmins(t, raw))
}

func TestFirstRunSetup_should_stop_offering_setup_on_a_host_that_finds_an_admin(t *testing.T) {
	pool, _ := startTwoFactorDB(t)
	hostA := newSetupHost(t, pool, "token-of-host-a")
	hostB := newSetupHost(t, pool, "token-of-host-b")
	status, err := postSetup(hostA.URL, "token-of-host-a", "first-admin@example.com")
	require.NoError(t, err)
	require.Equal(t, http.StatusSeeOther, status)
	status, err = postSetup(hostB.URL, "token-of-host-b", "second-admin@example.com")
	require.NoError(t, err)
	require.Equal(t, http.StatusGone, status)

	resp, err := http.Get(hostB.URL + pathControlPanel + "/setup")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, http.StatusGone, resp.StatusCode)
}

func TestLoadBootstrap_should_print_the_token_when_no_user_exists(t *testing.T) {
	pool, _ := startTwoFactorDB(t)
	var stderr bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))

	_, err := controlpanel.LoadBootstrap(context.Background(), pool, config.BootstrapTokenOutputLog, "", logger, &stderr)
	require.NoError(t, err)

	assert.Contains(t, stderr.String(), "GG Scale bootstrap token: ")
}

func TestLoadBootstrap_should_print_nothing_when_a_user_exists(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	createPlatformAdminUser(t, raw, "existing-admin@example.com")
	var stderr bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))

	_, err := controlpanel.LoadBootstrap(context.Background(), pool, config.BootstrapTokenOutputLog, "", logger, &stderr)
	require.NoError(t, err)

	assert.Empty(t, stderr.String())
}

type loadResult struct {
	bootstrap *controlpanel.Bootstrap
	stderr    string
	err       error
}

func loadBootstrapAsync(ctx context.Context, pool *db.Pool, stderr io.Writer) <-chan loadResult {
	done := make(chan loadResult, 1)
	go func() {
		var out bytes.Buffer
		if stderr == nil {
			stderr = &out
		}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		b, err := controlpanel.LoadBootstrap(ctx, pool, config.BootstrapTokenOutputLog, "", logger, stderr)
		done <- loadResult{bootstrap: b, stderr: out.String(), err: err}
	}()
	return done
}

// waitForLockWaiterOrDone waits until a backend of this test database waits
// for a lock, or until done has a result. It returns that result, or nil
// when a backend waits.
func waitForLockWaiterOrDone[T any](t *testing.T, raw *pgxpool.Pool, done <-chan T) *T {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case res := <-done:
			return &res
		default:
		}
		var n int
		err := raw.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		if err == nil && n > 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the call neither ended nor waited for a lock")
	return nil
}

var tokenLine = regexp.MustCompile(`GG Scale bootstrap token: (\S+)`)

func TestLoadBootstrap_should_write_no_token_when_another_host_commits_the_first_admin_meanwhile(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()

	// Arrange: another host is in its setup transaction. It holds the
	// first-admin lock and has inserted its admin, not committed yet.
	other, err := raw.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Rollback(context.Background()) })
	q := sqlcgen.New(other)
	require.NoError(t, q.LockFirstControlPanelAdmin(ctx))
	_, err = q.CreateFirstControlPanelAdmin(ctx, sqlcgen.CreateFirstControlPanelAdminParams{
		Email: "first-admin@example.com", PasswordHash: []byte("not-a-real-hash"),
	})
	require.NoError(t, err)
	done := loadBootstrapAsync(ctx, pool, nil)
	early := waitForLockWaiterOrDone(t, raw, done)

	// Act: the other host commits.
	require.NoError(t, other.Commit(ctx))
	var res loadResult
	if early != nil {
		res = *early
	} else {
		res = <-done
	}
	require.NoError(t, res.err)

	// Assert
	assert.Empty(t, res.stderr)
}

func TestLoadBootstrap_should_release_the_lock_after_the_token_is_out(t *testing.T) {
	pool, _ := startTwoFactorDB(t)
	res := <-loadBootstrapAsync(context.Background(), pool, nil)
	require.NoError(t, res.err)
	m := tokenLine.FindStringSubmatch(res.stderr)
	require.Len(t, m, 2, res.stderr)
	host := newSetupHostWith(t, pool, res.bootstrap)

	status, err := postSetup(host.URL, m[1], "first-admin@example.com")
	require.NoError(t, err)

	assert.Equal(t, http.StatusSeeOther, status)
}

// receiveWithin returns the next value of ch, or fails the test after 10
// seconds, so that a hang fails this test and not the whole package run.
func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not happen within 10 seconds", what)
		var zero T
		return zero
	}
}

// blockingWriter does not return until release closes, like a stderr pipe
// that nobody reads. It closes reached when the first Write starts.
type blockingWriter struct {
	reached chan struct{}
	release chan struct{}
	once    *sync.Once
}

func newBlockingWriter() blockingWriter {
	return blockingWriter{reached: make(chan struct{}), release: make(chan struct{}), once: &sync.Once{}}
}

func (w blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.reached) })
	<-w.release
	return len(p), nil
}

func TestLoadBootstrap_should_free_the_lock_when_the_token_write_blocks(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	stuck := newBlockingWriter()
	t.Cleanup(func() { close(stuck.release) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := loadBootstrapAsync(ctx, pool, stuck)
	select {
	case <-stuck.reached:
	case res := <-done:
		t.Fatalf("LoadBootstrap ended before the token write: %v", res.err)
	case <-time.After(10 * time.Second):
		t.Fatal("LoadBootstrap did not reach the token write within 10 seconds")
	}

	// Act: the start time ends while the write blocks.
	cancel()
	res := receiveWithin(t, done, "the end of LoadBootstrap after the cancel")
	require.Error(t, res.err)

	// pgx closes the connection when the rollback fails on the ended ctx;
	// Postgres frees the lock when it sees the close, a short time later.
	assert.Eventually(t, func() bool {
		var got bool
		err := raw.QueryRow(context.Background(),
			`SELECT pg_try_advisory_xact_lock(hashtextextended('control_panel_first_admin', 0))`).Scan(&got)
		return err == nil && got
	}, 10*time.Second, 20*time.Millisecond)
}
