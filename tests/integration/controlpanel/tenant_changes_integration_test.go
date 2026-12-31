//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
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
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/storagelimit"
	"github.com/automoto/gg-scale/internal/verifycode"
)

// panelPool changes the pool of a test panel.
type panelPool struct {
	tracer pgx.QueryTracer
	// asOwner keeps the role that owns the tables. The server uses
	// ggscale_app, which row security limits.
	asOwner bool
	max     int32
}

// newPanel is newTokenPanel on a pool with the role of the real server.
func newPanel(t *testing.T, opts panelPool, change func(*controlpanel.Deps)) tokenPanel {
	t.Helper()
	_, raw := startTwoFactorDB(t)
	p := tokenPanel{raw: raw}
	require.NoError(t, raw.QueryRow(context.Background(), `INSERT INTO tenants (name) VALUES ('panel') RETURNING id`).Scan(&p.tenantID))
	p.project = createLeaderboardProject(t, raw, p.tenantID, "game")
	return p.panelServer(t, opts, change)
}

// panelServer mounts one more server on the database of p. It has its own
// pool and role policy, like a second app host.
func (p tokenPanel) panelServer(t *testing.T, opts panelPool, change func(*controlpanel.Deps)) tokenPanel {
	t.Helper()
	ctx := context.Background()
	cfg := p.raw.Config()
	if opts.tracer != nil {
		cfg.ConnConfig.Tracer = opts.tracer
	}
	if opts.max > 0 {
		cfg.MaxConns = opts.max
	}
	if !opts.asOwner {
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
			return err
		}
	}
	app, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	pool := db.NewPool(app)
	p.authz, err = rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(p.authz.Close)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	credCipher, err := secretseal.Load(ctx, plainStore(t, pool), "")
	require.NoError(t, err)
	deps := controlpanel.Deps{
		Pool: pool, Mailer: noopMailer, RBAC: p.authz, CredentialCipher: credCipher,
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
		StorageLimits: storagelimit.NewStore(pool),
		Config:        controlpanel.Config{Mount: true, FleetEnabled: true},
	}
	if change != nil {
		change(&deps)
	}
	root := chi.NewRouter()
	root.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(heldRequestHeader) != "" {
				r = r.WithContext(context.WithValue(r.Context(), heldRequestKey{}, true))
			}
			next.ServeHTTP(w, r)
		})
	})
	root.Mount(pathControlPanel, controlpanel.New(deps))
	p.srv = httptest.NewServer(root)
	t.Cleanup(p.srv.Close)
	return p
}

func (p tokenPanel) tenantURL(suffix string) string {
	return fmt.Sprintf("%s%s/tenants/%d%s", p.srv.URL, pathControlPanel, p.tenantID, suffix)
}

func (p tokenPanel) scalar(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, p.raw.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func (p tokenPanel) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := p.raw.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func (p tokenPanel) owners(t *testing.T) int64 {
	t.Helper()
	return p.scalar(t, `SELECT count(*) FROM control_panel_memberships WHERE tenant_id = $1 AND role = 'owner'`, p.tenantID)
}

func (p tokenPanel) audits(t *testing.T) int64 {
	t.Helper()
	return p.scalar(t, `SELECT (SELECT count(*) FROM audit_log)
		+ (SELECT count(*) FROM platform_audit_log WHERE action <> 'control_panel.login')`)
}

// ownersAfterTwoRemovals lets owner A remove owner B. When A has counted the
// owners, B removes A. It returns the number of owners that remain.
func ownersAfterTwoRemovals(t *testing.T, opts panelPool) int64 {
	t.Helper()
	gate := newQueryGate("name: DeleteControlPanelMembershipUnlessSelf")
	opts.tracer = gate
	p := newPanel(t, opts, nil)
	t.Cleanup(gate.open)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	remove := func(m teamOwner) string { return p.tenantURL(fmt.Sprintf("/team/members/%d/remove", m.membershipID)) }

	aDone := make(chan error, 1)
	go func() { aDone <- postFormHeld(a.client, remove(b), url.Values{"_csrf": {a.csrf}}) }()
	waitFor(t, gate.reached, "owner A counts the owners")
	bDone := make(chan error, 1)
	go func() {
		resp, err := b.client.PostForm(remove(a), url.Values{"_csrf": {b.csrf}})
		if err == nil {
			err = resp.Body.Close()
		}
		bDone <- err
	}()
	// With a lock that works, B waits for A here.
	var bErr error
	finished := false
	select {
	case bErr = <-bDone:
		finished = true
	case <-time.After(2 * time.Second):
	}
	gate.open()
	require.NoError(t, <-aDone)
	if !finished {
		bErr = <-bDone
	}
	require.NoError(t, bErr)
	return p.owners(t)
}

func TestTeam_should_keep_an_owner_when_two_owners_remove_each_other(t *testing.T) {
	assert.Equal(t, int64(1), ownersAfterTwoRemovals(t, panelPool{}))
}

// The same order on a pool that row security does not limit: the lock works.
func TestTeam_control_should_keep_an_owner_when_the_role_can_lock_the_tenant_row(t *testing.T) {
	assert.Equal(t, int64(1), ownersAfterTwoRemovals(t, panelPool{asOwner: true}))
}

// The accept of an invite demotes owner A while A removes owner B.
func TestTeam_should_keep_an_owner_when_a_removal_meets_an_invite_accept(t *testing.T) {
	gate := newQueryGate("name: CreateControlPanelMembership")
	p := newPanel(t, panelPool{tracer: gate}, nil)
	t.Cleanup(gate.open)
	a := addTeamOwner(t, p, "owner-a@example.com")
	b := addTeamOwner(t, p, "owner-b@example.com")
	_, _, inviter := p.member(t, "admin@example.com", "admin")
	const code = "demote-owner-a"
	p.exec(t, `INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
		VALUES ('owner-a@example.com', $1, 'tenant_admin', $2, now() + interval '1 hour', $3)`, p.tenantID, verifycode.HashToken(code), inviter)
	acceptURL := p.srv.URL + inviteAcceptPath
	browser := newBrowser(t)
	form := acceptForm(t, browser, acceptURL, code)
	form.Set("password", tfTestPassword)

	done := make(chan error, 1)
	go func() { done <- postFormHeld(browser, acceptURL, form) }()
	waitFor(t, gate.reached, "the accept counts the owners")
	removed := postAsync(t, a.client, p.tenantURL(fmt.Sprintf("/team/members/%d/remove", b.membershipID)), url.Values{"_csrf": {a.csrf}}, false)
	waitForLock(t, p.raw, removed)
	gate.open()
	require.NoError(t, <-done)
	<-removed

	assert.Equal(t, int64(1), p.owners(t))
}

// failFirstMailer loses the first message.
type failFirstMailer struct {
	fail atomic.Bool
	sent atomic.Int32
}

func (m *failFirstMailer) Send(context.Context, mailer.Message) error {
	if m.fail.CompareAndSwap(true, false) {
		return errors.New("mail server is down")
	}
	m.sent.Add(1)
	return nil
}

// approvalMails approves a signup request two times and returns the number
// of approval mails that were sent.
func approvalMails(t *testing.T, firstFails bool) int32 {
	t.Helper()
	m := &failFirstMailer{}
	m.fail.Store(firstFails)
	p := newPanel(t, panelPool{}, func(d *controlpanel.Deps) {
		d.Mailer = m
		d.Config.MailFrom = "no-reply@example.test"
	})
	admin := p.platformAdmin(t)
	id := p.scalar(t, `INSERT INTO tenant_signup_requests (email, requested_tenant_name, project_description)
		VALUES ('studio@example.com', 'Studio', 'a game') RETURNING id`)
	for range 2 {
		tfPostForm(t, admin.client, fmt.Sprintf("%s%s/admin/tenant-signups/%d/approve", p.srv.URL, pathControlPanel, id),
			url.Values{"_csrf": {admin.csrf}, "tenant_name": {"Studio"}})
	}
	require.Equal(t, int64(1), p.scalar(t, `SELECT count(*) FROM tenant_signup_requests WHERE status = 'approved'`))
	return m.sent.Load()
}

func TestTenantSignupApproval_should_send_the_approval_again_when_the_first_mail_failed(t *testing.T) {
	assert.Equal(t, int32(1), approvalMails(t, true))
}

func TestTenantSignupApproval_control_should_send_one_approval_when_the_mail_works(t *testing.T) {
	assert.Equal(t, int32(1), approvalMails(t, false))
}

// failAudit makes each later insert of an audit row fail.
func (p tokenPanel) failAudit(t *testing.T) {
	t.Helper()
	p.exec(t, `CREATE FUNCTION fail_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit is down'; END $$`)
	p.exec(t, `CREATE TRIGGER fail_audit BEFORE INSERT ON platform_audit_log FOR EACH ROW EXECUTE FUNCTION fail_audit()`)
	p.exec(t, `CREATE TRIGGER fail_audit BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION fail_audit()`)
}

// platformAdmin signs in a platform admin.
func (p tokenPanel) platformAdmin(t *testing.T) teamOwner {
	t.Helper()
	const email = "platform-admin@example.com"
	id := createPlatformAdminUser(t, p.raw, email)
	require.NoError(t, p.authz.ReloadPolicy())
	c, csrf := loginAsAdmin(t, p.srv, p.raw, id, email)
	return teamOwner{client: c, csrf: csrf, userID: id}
}

func TestAuditLog_should_not_clear_the_custom_token_key_when_the_audit_row_fails(t *testing.T) {
	p := newPanel(t, panelPool{}, nil)
	a := addTeamOwner(t, p, "owner-a@example.com")
	p.exec(t, `UPDATE tenants SET custom_token_public_key = 'stored key' WHERE id = $1`, p.tenantID)
	p.failAudit(t)

	tfPostForm(t, a.client, p.tenantURL("/settings/custom-token"), url.Values{"_csrf": {a.csrf}, "custom_token_public_key": {""}})

	assert.Equal(t, int64(1), p.scalar(t, `SELECT count(*) FROM tenants WHERE id = $1 AND custom_token_public_key = 'stored key'`, p.tenantID))
}

func TestAuditLog_should_not_set_the_tenant_storage_limit_when_the_audit_row_fails(t *testing.T) {
	p := newPanel(t, panelPool{}, nil)
	admin := p.platformAdmin(t)
	p.failAudit(t)

	tfPostForm(t, admin.client, p.tenantURL("/rate-limits/storage"), url.Values{"_csrf": {admin.csrf}, "max_value_mb": {"1"}})

	assert.Equal(t, int64(0), p.scalar(t, `SELECT count(*) FROM storage_limits WHERE tenant_id = $1`, p.tenantID))
}

func TestAuditLog_control_should_not_set_the_project_storage_limit_when_the_audit_row_fails(t *testing.T) {
	p := newPanel(t, panelPool{}, nil)
	a := addTeamOwner(t, p, "owner-a@example.com")
	p.failAudit(t)

	resp, _ := tfPostForm(t, a.client, p.tenantURL(fmt.Sprintf("/rate-limits/projects/%d/storage", p.project)),
		url.Values{"_csrf": {a.csrf}, "max_value_mb": {"0.1"}})

	assert.Equal(t, []int64{http.StatusInternalServerError, 0},
		[]int64{int64(resp.StatusCode), p.scalar(t, `SELECT count(*) FROM storage_limits WHERE tenant_id = $1`, p.tenantID)})
}

func TestAuditLog_should_record_a_new_project(t *testing.T) {
	p := newPanel(t, panelPool{}, nil)
	a := addTeamOwner(t, p, "owner-a@example.com")
	before := p.audits(t)

	tfPostForm(t, a.client, p.tenantURL("/projects"), url.Values{"_csrf": {a.csrf}, "name": {"new project"}})

	require.Equal(t, int64(1), p.scalar(t, `SELECT count(*) FROM projects WHERE name = 'new project'`))
	assert.Equal(t, before+1, p.audits(t))
}

func (p tokenPanel) invite(t *testing.T, tenantID *int64, email, role, code string, by int64) int64 {
	t.Helper()
	return p.scalar(t, `INSERT INTO control_panel_invitations (email, tenant_id, role, code_hash, expires_at, invited_by_user_id)
		VALUES ($1, $2, $3, $4, now() + interval '1 hour', $5) RETURNING id`, email, tenantID, role, verifycode.HashToken(code), by)
}

func (p tokenPanel) accept(t *testing.T, code string) {
	t.Helper()
	acceptURL := p.srv.URL + inviteAcceptPath
	browser := newBrowser(t)
	form := acceptForm(t, browser, acceptURL, code)
	form.Set("password", tfTestPassword)
	resp, body := tfPostForm(t, browser, acceptURL, form)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
}

func TestAuditLog_should_record_the_membership_of_an_accepted_invite(t *testing.T) {
	p := newPanel(t, panelPool{}, nil)
	a := addTeamOwner(t, p, "owner-a@example.com")
	p.invite(t, &p.tenantID, "new@example.com", "tenant_admin", "new-member", a.userID)
	before := p.audits(t)

	p.accept(t, "new-member")

	assert.Greater(t, p.audits(t), before)
}

func TestAuditLog_should_record_a_promotion_to_platform_admin(t *testing.T) {
	p := newPanel(t, panelPool{}, nil)
	admin := p.platformAdmin(t)
	createVerifiedUser(t, p.raw, "promoted@example.com")
	p.invite(t, nil, "promoted@example.com", "platform_admin", "promote", admin.userID)
	before := p.audits(t)

	p.accept(t, "promote")

	require.Equal(t, int64(1), p.scalar(t, `SELECT count(*) FROM control_panel_users WHERE email = 'promoted@example.com' AND is_platform_admin`))
	assert.Greater(t, p.audits(t), before)
}

// revokeInviteAudits revokes an invite that is in the given state and returns
// the number of revoke rows in the audit log.
func revokeInviteAudits(t *testing.T, accepted bool) int64 {
	t.Helper()
	p := newPanel(t, panelPool{}, nil)
	a := addTeamOwner(t, p, "owner-a@example.com")
	id := p.invite(t, &p.tenantID, "new@example.com", "tenant_admin", "new-member", a.userID)
	if accepted {
		p.accept(t, "new-member")
	}
	tfPostForm(t, a.client, p.tenantURL(fmt.Sprintf("/team/invites/%d/revoke", id)), url.Values{"_csrf": {a.csrf}})
	return p.scalar(t, `SELECT count(*) FROM platform_audit_log WHERE action = 'control_panel.invite.revoke'`)
}

func TestAuditLog_should_not_record_the_revoke_of_an_accepted_invite(t *testing.T) {
	assert.Equal(t, int64(0), revokeInviteAudits(t, true))
}

func TestAuditLog_control_should_record_the_revoke_of_an_open_invite(t *testing.T) {
	assert.Equal(t, int64(1), revokeInviteAudits(t, false))
}

// policyGate holds the first policy load after arm. The rows are read then,
// and the new policy is not yet in use.
type policyQueryKey struct{}

type policyGate struct {
	armed   atomic.Bool
	reached chan struct{}
	release chan struct{}
}

func (g *policyGate) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "FROM casbin_rule") && g.armed.CompareAndSwap(true, false) {
		return context.WithValue(ctx, policyQueryKey{}, true)
	}
	return ctx
}

func (g *policyGate) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(policyQueryKey{}) == nil {
		return
	}
	close(g.reached)
	select {
	case <-g.release:
	case <-time.After(gateLimit):
	}
}

func removedRoleStillAllowed(t *testing.T, overlap bool) bool {
	t.Helper()
	gate := &policyGate{reached: make(chan struct{}), release: make(chan struct{})}
	p := newPanel(t, panelPool{tracer: gate}, nil)
	_, _, id := p.member(t, "admin@example.com", "admin")
	oldLoad := make(chan error, 1)
	if overlap {
		gate.armed.Store(true)
		go func() { oldLoad <- p.authz.ReloadPolicy() }()
		waitFor(t, gate.reached, "the 10 s reload has its rows")
	}
	p.exec(t, `DELETE FROM casbin_rule WHERE ptype = 'g' AND v0 = $1`, rbac.ControlPanelSubject(id))

	newLoad := make(chan error, 1)
	go func() { newLoad <- p.authz.ReloadPolicy() }()
	if overlap {
		time.Sleep(500 * time.Millisecond) // the new load has read its rows and waits for the write lock
		close(gate.release)
		require.NoError(t, <-oldLoad)
	}
	require.NoError(t, <-newLoad)
	allowed, err := p.authz.CanControlPanel(id, p.tenantID, rbac.ObjectProject, rbac.ActionManage)
	require.NoError(t, err)
	return allowed
}

func TestRolePolicy_should_deny_a_removed_role_after_the_reload_when_a_timed_reload_overlaps(t *testing.T) {
	assert.False(t, removedRoleStillAllowed(t, true))
}

func TestRolePolicy_control_should_deny_a_removed_role_after_the_reload(t *testing.T) {
	assert.False(t, removedRoleStillAllowed(t, false))
}

// signInTargetAfter trusts a browser, ends the access of the user, and signs
// in again from that browser. It returns the page that the sign-in opens.
func signInTargetAfter(t *testing.T, rev revocation, password string) string {
	t.Helper()
	const email = "lost-laptop@example.com"
	srv, raw, cipher := startGatedControlPanel(t, newQueryGate("no query"))
	userID := createVerifiedUser(t, raw, email)
	secret := enrollTwoFactor(t, raw, cipher, userID, email)
	laptop := newBrowser(t)
	tfPostForm(t, laptop, srv.URL+tfLoginPath, loginForm(email))
	tfPostForm(t, laptop, srv.URL+tfChallenge, url.Values{"code": {totpNow(t, secret)}, "trust_device": {"1"}})
	require.NotNil(t, jarCookie(t, laptop, srv.URL, trustedDeviceCookieName))
	rev.run(t, raw, srv.URL, laptop, userID)

	form := loginForm(email)
	form.Set("password", password)
	resp, body := tfPostForm(t, laptop, srv.URL+tfLoginPath, form)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	return resp.Header.Get("Location")
}

func TestTrustedDevice_should_need_the_code_after_the_user_was_disabled(t *testing.T) {
	assert.Equal(t, tfChallenge, signInTargetAfter(t, revocations[2], tfTestPassword))
}

func TestTrustedDevice_control_should_need_the_code_after_a_password_reset(t *testing.T) {
	assert.Equal(t, tfChallenge, signInTargetAfter(t, revocations[0], newTestPassword))
}

func TestLogout_should_end_the_session_and_record_it(t *testing.T) {
	p := newPanel(t, panelPool{}, nil)
	a := addTeamOwner(t, p, "owner-a@example.com")

	tfPostForm(t, a.client, p.srv.URL+pathControlPanel+"/logout", url.Values{"_csrf": {a.csrf}})

	assert.Equal(t, []int64{0, 1}, []int64{
		p.scalar(t, `SELECT count(*) FROM control_panel_sessions WHERE control_panel_user_id = $1 AND revoked_at IS NULL`, a.userID),
		p.scalar(t, `SELECT count(*) FROM platform_audit_log WHERE action = 'control_panel.logout'`),
	})
}

// The user changes while an accept is open that compared the old password.
func TestAccept_should_be_refused_when_the_user_changes_after_the_password_check(t *testing.T) {
	const email, code = "invited@example.com", "open-accept"
	accepts := map[string]struct {
		path    string
		prepare func(t *testing.T, p tokenPanel, by int64)
	}{
		"platform invite": {inviteAcceptPath, func(t *testing.T, p tokenPanel, by int64) {
			p.invite(t, nil, email, "platform_admin", code, by)
		}},
		"team invite": {inviteAcceptPath, func(t *testing.T, p tokenPanel, by int64) {
			p.invite(t, &p.tenantID, email, "tenant_admin", code, by)
		}},
		"signup": {signupAcceptPath, func(t *testing.T, p tokenPanel, _ int64) {
			p.exec(t, `INSERT INTO tenant_signup_requests (email, requested_tenant_name, project_description, status, code_hash, code_expires_at)
				VALUES ($1, 'Studio', 'a game', 'approved', $2, now() + interval '1 hour')`, email, verifycode.HashToken(code))
		}},
	}
	changes := map[string]struct {
		sql  string
		want int
	}{
		"password reset": {`UPDATE control_panel_users SET password_hash = '\x00' WHERE id = $1`, http.StatusUnauthorized},
		"disable":        {`UPDATE control_panel_users SET disabled_at = now() WHERE id = $1`, http.StatusForbidden},
		"new address":    {`UPDATE control_panel_users SET email = 'other@example.com' WHERE id = $1`, http.StatusUnauthorized},
	}
	for acceptName, accept := range accepts {
		for changeName, change := range changes {
			t.Run(acceptName+", "+changeName, func(t *testing.T) {
				p := newPanel(t, panelPool{}, nil)
				id := createVerifiedUser(t, p.raw, email)
				accept.prepare(t, p, p.platformAdmin(t).userID)
				browser := newBrowser(t)
				form := acceptForm(t, browser, p.srv.URL+accept.path, code)
				form.Set("password", tfTestPassword)
				open, err := p.raw.Begin(t.Context())
				require.NoError(t, err)
				defer func() { _ = open.Rollback(context.Background()) }()
				_, err = open.Exec(t.Context(), change.sql, id)
				require.NoError(t, err)

				done := postAsync(t, browser, p.srv.URL+accept.path, form, false)
				status, ended := waitForLock(t, p.raw, done)
				require.NoError(t, open.Commit(t.Context()))
				if !ended {
					status = <-done
				}

				rights := p.scalar(t, `SELECT (SELECT count(*) FROM control_panel_memberships WHERE control_panel_user_id = $1)
					+ (SELECT count(*) FROM control_panel_users WHERE id = $1 AND is_platform_admin)`, id)
				assert.Equal(t, []int64{int64(change.want), 0}, []int64{int64(status), rights}, "status, rights")
			})
		}
	}
}

func TestPlayerAccountDisable_should_delete_the_trusted_devices_of_the_account(t *testing.T) {
	p := newPanel(t, panelPool{}, nil)
	admin := p.platformAdmin(t)
	var account string
	require.NoError(t, p.raw.QueryRow(context.Background(), `WITH a AS (
		INSERT INTO player_accounts (email, password_hash) VALUES ('player@example.com', 'x'::bytea) RETURNING id)
		INSERT INTO player_account_trusted_devices (player_account_id, token_hash, expires_at)
		SELECT id, 'device'::bytea, now() + interval '30 days' FROM a RETURNING player_account_id::text`).Scan(&account))

	resp, body := tfPostForm(t, admin.client, p.srv.URL+pathControlPanel+"/admin/player-accounts/"+account+"/disable", url.Values{"_csrf": {admin.csrf}})

	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	assert.Zero(t, p.scalar(t, `SELECT count(*) FROM player_account_trusted_devices`))
}
