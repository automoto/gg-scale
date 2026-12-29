//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// tenantForm is one form post that waits for the row of the tenant.
type tenantForm struct {
	client *http.Client
	cookie *http.Cookie
	target string
	form   url.Values
}

func (f tenantForm) post() int {
	req, err := http.NewRequest(http.MethodPost, f.target, strings.NewReader(f.form.Encode()))
	if err != nil {
		return 0
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if f.cookie != nil {
		req.AddCookie(f.cookie)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// waitForStableLockWaiters returns when the number of sessions that wait for a
// lock is above zero and stays the same for some time.
func waitForStableLockWaiters(t *testing.T, c *cluster) {
	t.Helper()
	last, since := 0, time.Now()
	require.Eventually(t, func() bool {
		if n := lockWaiters(c, ""); n != last {
			last, since = n, time.Now()
		}
		return last > 0 && time.Since(since) > 500*time.Millisecond
	}, 15*time.Second, 20*time.Millisecond, "a stable number of lock waiters")
}

// seedTenantOwners adds n owners to the tenant and returns their addresses.
func seedTenantOwners(t *testing.T, c *cluster, tenantID int64, n int, password string) []string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	emails := make([]string, n)
	for i := range emails {
		emails[i] = fmt.Sprintf("owner-%d@example.com", i)
		var id int64
		require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
			`INSERT INTO control_panel_users (email, password_hash, email_verified_at) VALUES ($1, $2, now()) RETURNING id`,
			emails[i], hash).Scan(&id))
		seedControlPanelMembership(t, c, id, tenantID, "owner")
	}
	return emails
}

// The purge holds the row of its tenant. The forms of the control panel and
// the player site that wait for this row must leave connections for the other
// tenants, as the saves and sign-ups of the game API do.
func TestTenantLock_waiting_forms_of_one_tenant_should_not_stop_another_tenant(t *testing.T) {
	const (
		conns    = 10
		password = "correct-horse-battery-staple"
		code     = "raw-test-invite-code-very-long-for-security"
	)
	type env struct {
		c                   *cluster
		base                string
		tenantID, projectID int64
		owners              []string
	}
	// The transactions of one user also wait for the row of the user.
	panelForms := func(owners int, path string, fields url.Values) func(*testing.T, env) []tenantForm {
		return func(t *testing.T, e env) []tenantForm {
			var out []tenantForm
			for _, email := range e.owners[:owners] {
				cookie, csrf := controlPanelLoginCookieAndCSRF(t, e.base, email, password)
				form := url.Values{"_csrf": {csrf}}
				for name, value := range fields {
					form[name] = value
				}
				out = append(out, tenantForm{noRedirectClient(), cookie, fmt.Sprintf("%s/v1/control-panel/tenants/%d%s", e.base, e.tenantID, path), form})
			}
			return out
		}
	}
	inviteForms := func(t *testing.T, accept string) []tenantForm {
		client := jarClient(t)
		csrf := getPlayerCSRF(t, client, accept+"?code="+url.QueryEscape(code))
		return []tenantForm{{client, nil, accept, url.Values{"_csrf": {csrf}, "code": {code}, "password": {password}}}}
	}
	project, noKey := url.Values{"name": {"new game"}}, url.Values{"custom_token_public_key": {""}}
	for name, prepare := range map[string]func(*testing.T, env) []tenantForm{
		"project creates":              panelForms(2*conns, "/projects", project),
		"project creates of one owner": panelForms(1, "/projects", project),
		"custom-token keys":            panelForms(2*conns, "/settings/custom-token", noKey),
		"team member removes":          panelForms(2*conns, "/team/members/999999/remove", nil),
		"tenant disables":              panelForms(2*conns, "/settings/disable", nil),
		"team invite accepts": func(t *testing.T, e env) []tenantForm {
			_, err := e.c.bootstrapPool.Exec(context.Background(),
				`INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
				 SELECT 'invitee@example.com', $1, 'tenant_admin', $2, now() + interval '1 day', id
				 FROM control_panel_users WHERE email = $3`,
				e.tenantID, verifycode.HashToken(code), e.owners[0])
			require.NoError(t, err)
			return inviteForms(t, e.base+"/v1/control-panel/invite/accept")
		},
		"player invite accepts": func(t *testing.T, e env) []tenantForm {
			seedVerifiedPlayerAccount(t, e.c, "invitee@example.com", password)
			_, err := e.c.bootstrapPool.Exec(context.Background(),
				`INSERT INTO player_invitations (tenant_id, project_id, email, code_hash, expires_at, invited_by_user_id)
				 SELECT $1, $2, 'invitee@example.com', $3, now() + interval '1 day', id
				 FROM control_panel_users WHERE email = $4`,
				e.tenantID, e.projectID, verifycode.HashToken(code), e.owners[0])
			require.NoError(t, err)
			return inviteForms(t, fmt.Sprintf("%s/v1/players/p/%d/invite/accept", e.base, e.projectID))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			tenantA, projectA := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "busy")
			tenantB, projectB := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "other")
			reader := insertPlayer(t, c, tenantB, projectB, "reader")
			owners := seedTenantOwners(t, c, tenantA, 2*conns, password)
			setMaxConns(t, c, conns)
			srv, _ := newControlPanelAndPlayerServerWithLimiter(t, c, controlpanel.Config{
				Mount: true, BaseURL: "http://app.example.test", MailFrom: "no-reply@example.test",
			}, branchAllowAllLimiter{})
			forms := prepare(t, env{c, srv.URL, tenantA, projectA, owners})

			status := otherTenantStatus(t, c, serverStorageURL(srv.URL, reader, ""), forms,
				`SELECT 1 FROM tenants WHERE id = $1 FOR NO KEY UPDATE`, tenantA)

			assert.Equal(t, http.StatusOK, status)
		})
	}
}

// Each write of a player account locks the row of the account.
func TestAccountLock_waiting_forms_of_one_account_should_not_stop_the_others(t *testing.T) {
	const (
		conns    = 10
		password = "correct-horse-battery-staple"
	)
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "other")
	reader := insertPlayer(t, c, tenantID, projectID, "reader")
	seedVerifiedPlayerAccount(t, c, "me@example.com", password)
	setMaxConns(t, c, conns)
	srv, _ := newControlPanelAndPlayerServerWithLimiter(t, c, controlpanel.Config{}, branchAllowAllLimiter{})
	base := srv.URL + "/v1/players/account"
	client := loginPlayerAccount(t, base, "me@example.com", password)
	csrf := getPlayerCSRF(t, client, base+"/friends")
	form := tenantForm{client, nil, base + "/friends/request", url.Values{"_csrf": {csrf}, "target": {"friend@example.com"}}}

	status := otherTenantStatus(t, c, serverStorageURL(srv.URL, reader, ""), []tenantForm{form},
		`SELECT 1 FROM player_accounts WHERE email = $1 FOR NO KEY UPDATE`, "me@example.com")

	assert.Equal(t, http.StatusOK, status)
}

// otherTenantStatus holds the row that lock selects and posts the forms, two
// for each connection. Then it returns the status of a storage list of the
// tenant with the key "other", or 0 when it gets no answer in 3 s.
func otherTenantStatus(t *testing.T, c *cluster, listURL string, forms []tenantForm, lock string, arg any) int {
	t.Helper()
	ctx := context.Background()
	holder, err := c.bootstrapPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(ctx) }()
	_, err = holder.Exec(ctx, lock, arg)
	require.NoError(t, err)
	var wg sync.WaitGroup
	// The first one waits before the others start, so the others also meet the
	// rows that it holds.
	wg.Go(func() { forms[0].post() })
	waitForLockWaiters(t, c, "", 1)
	for i := 1; i < 2*int(c.appPool.Config().MaxConns); i++ {
		wg.Go(func() { forms[i%len(forms)].post() })
	}
	waitForStableLockWaiters(t, c)

	done := make(chan int, 1)
	go func() { done <- storageRequestStatus(http.MethodGet, listURL, "other", "", nil, "").status }()
	status := 0
	select {
	case status = <-done:
	case <-time.After(3 * time.Second):
	}
	require.NoError(t, holder.Rollback(ctx))
	wg.Wait()
	return status
}

// One person has many sessions of one account.
func TestAccountLock_many_sessions_of_one_account_should_not_stop_the_others(t *testing.T) {
	const (
		conns    = 10
		password = "correct-horse-battery-staple"
	)
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "other")
	reader := insertPlayer(t, c, tenantID, projectID, "reader")
	seedVerifiedPlayerAccount(t, c, "me@example.com", password)
	setMaxConns(t, c, conns)
	srv, _ := newControlPanelAndPlayerServerWithLimiter(t, c, controlpanel.Config{}, branchAllowAllLimiter{})
	base := srv.URL + "/v1/players/account"
	var forms []tenantForm
	for range 2 * conns {
		client := loginPlayerAccount(t, base, "me@example.com", password)
		csrf := getPlayerCSRF(t, client, base+"/friends")
		forms = append(forms, tenantForm{client, nil, base + "/friends/request", url.Values{"_csrf": {csrf}, "target": {"friend@example.com"}}})
	}

	status := otherTenantStatus(t, c, serverStorageURL(srv.URL, reader, ""), forms,
		`SELECT 1 FROM player_accounts WHERE email = $1 FOR NO KEY UPDATE`, "me@example.com")

	assert.Equal(t, http.StatusOK, status)
}
