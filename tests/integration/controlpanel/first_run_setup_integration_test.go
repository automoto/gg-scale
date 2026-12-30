//go:build integration

// e2e:bucket a

package controlpanel_test

// Replays of specs/quint/first_run_setup.qnt against the real setup handler:
// two app hosts on one database, each with its own bootstrap token.

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
)

const setupTestPassword = "first-run-setup-password"

// newSetupHost mounts the control panel of one app host whose first-run
// token is token.
func newSetupHost(t *testing.T, pool *db.Pool, token string) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	credCipher, err := secretseal.Load(ctx, pool, "")
	require.NoError(t, err)

	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Config: controlpanel.Config{Mount: true}, Mailer: noopMailer, RBAC: authorizer,
		CredentialCipher: credCipher,
		Bootstrap:        controlpanel.NewBootstrap(token, ""),
		VerifySigningKey: []byte(testEmailVerifySigningKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv
}

// postSetup sends the last setup form and returns the status code. It runs
// in a goroutine too, so it reports an error in place of a failed test.
func postSetup(base, token, email string) (int, error) {
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	form := url.Values{"bootstrap_token": {token}, "email": {email}, "password": {setupTestPassword}}
	resp, err := client.PostForm(base+pathControlPanel+"/setup", form)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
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
