//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/jobs"
)

const banPageKey = "ban-page"

// purgedWorld has one game, an admin in the control panel, and one person who
// signs in with a custom token.
type purgedWorld struct {
	t               *testing.T
	c               *cluster
	url, csrf       string
	cookie          *http.Cookie
	tenant, project int64
	priv            ed25519.PrivateKey
}

func newPurgedWorld(t *testing.T) *purgedWorld {
	t.Helper()
	c := startCluster(t)
	w := &purgedWorld{t: t, c: c}
	w.tenant, w.project = seedTenantWithAPIKey(t, c.bootstrapPool, 0, banPageKey)
	w.priv = seedCustomTokenKey(t, c, w.tenant)
	adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, w.tenant, "admin")
	srv, _ := newControlPanelAndPlayerServer(t, c)
	w.url = srv.URL
	w.cookie, w.csrf = controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")
	return w
}

func (w *purgedWorld) signIn() int {
	w.t.Helper()
	resp, _ := doJSON(w.t, http.MethodPost, w.url+"/v1/auth/custom-token", banPageKey,
		map[string]string{"token": signCustomToken(w.t, w.priv, "person-1")})
	return resp.StatusCode
}

// post sends a form of the control panel; path starts after the project.
func (w *purgedWorld) post(path string, form url.Values) int {
	w.t.Helper()
	form.Set("_csrf", w.csrf)
	resp := postForm(w.t, noRedirectClient(), w.base()+path, form, w.cookie)
	resp.Body.Close()
	return resp.StatusCode
}

func (w *purgedWorld) base() string {
	return fmt.Sprintf("%s/v1/control-panel/tenants/%d/projects/%d/players", w.url, w.tenant, w.project)
}

func (w *purgedWorld) exec(sql string, args ...any) {
	w.t.Helper()
	_, err := w.c.bootstrapPool.Exec(w.t.Context(), sql, args...)
	require.NoError(w.t, err)
}

// deleteAndPurge is the delete request of the person and the purge 30 days later.
func (w *purgedWorld) deleteAndPurge(player int64) {
	w.t.Helper()
	w.exec(`UPDATE project_players SET delete_requested_at = now() - interval '31 days',
		disabled_at = COALESCE(disabled_at, now() - interval '31 days') WHERE id = $1`, player)
	require.NoError(w.t, jobs.SweepDuePlayerDeletes(w.t.Context(), db.NewPool(w.c.appPool), 720*time.Hour, time.Now()))
	require.Zero(w.t, countSQL(w.t, w.c, `SELECT count(*) FROM project_players WHERE id = $1`, player))
}

func (w *purgedWorld) lift(kind, ref string) int {
	return w.post("/bans/lift", url.Values{"kind": {kind}, "ref": {ref}})
}

func TestPurge_should_keep_a_banned_person_out_until_an_admin_lifts_the_ban(t *testing.T) {
	w := newPurgedWorld(t)
	_, player := customTokenLogin(t, w.url, banPageKey, w.priv, "person-1")
	account := linkPlayerAccountReturningID(t, w.c, player)
	require.Equal(t, http.StatusSeeOther, w.post(fmt.Sprintf("/%d/ban", player), url.Values{"ban": {"true"}, "reason": {"cheats"}}))
	w.deleteAndPurge(player)

	banned := w.signIn()
	page := getWithCookie(t, w.base()+"/bans", w.cookie)
	lifted := w.lift("account", account)
	after := w.signIn()

	assert.Equal(t, []int{http.StatusForbidden, http.StatusSeeOther, http.StatusOK}, []int{banned, lifted, after})
	assert.Contains(t, page, fmt.Sprintf("acct-%d<wbr", player))
	assert.Contains(t, page, "cheats")
}

func TestPurge_should_keep_a_disabled_player_out_until_an_admin_lets_it_in(t *testing.T) {
	w := newPurgedWorld(t)
	_, player := customTokenLogin(t, w.url, banPageKey, w.priv, "person-1")
	require.Equal(t, http.StatusSeeOther, w.post(fmt.Sprintf("/%d/disable", player), url.Values{"enable": {"false"}}))
	w.exec(`UPDATE project_players SET disabled_at = disabled_at - interval '40 days' WHERE id = $1`, player)
	w.deleteAndPurge(player)

	blocked := w.signIn()
	page := getWithCookie(t, w.base()+"/bans", w.cookie)
	lifted := w.lift("player", fmt.Sprint(player))
	after := w.signIn()

	assert.Equal(t, []int{http.StatusForbidden, http.StatusSeeOther, http.StatusOK}, []int{blocked, lifted, after})
	assert.Contains(t, page, fmt.Sprintf("Player %d", player))
}

func TestPurge_should_keep_a_disabled_email_player_out(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, banPageKey)
	srv, rec := newControlPanelAndPlayerServer(t, c)
	w := &purgedWorld{t: t, c: c, url: srv.URL}
	p := signupVerifiedPlayer(t, srv.URL, banPageKey, rec, "person@example.test", linkOwnerPW)
	w.exec(`UPDATE project_players SET disabled_at = now() - interval '40 days' WHERE id = $1`, p.PlayerID)
	w.deleteAndPurge(p.PlayerID)

	mails := len(rec.Snapshot())
	signupEmail(t, srv.URL, banPageKey, "person@example.test", linkOwnerPW)
	code, ok := mailedCodeSince(t, rec, mails)
	require.True(t, ok, "the sign-up mailed no code")
	status, _ := verifyEmail(t, srv.URL, banPageKey, "", "person@example.test", code, linkOwnerPW)

	assert.Equal(t, http.StatusForbidden, status)
}

// A person who left by themselves can come back, and nothing about them stays.
func TestPurge_should_keep_no_data_of_a_player_that_nobody_blocked(t *testing.T) {
	for name, disable := range map[string]string{
		"deleted": `SELECT $1::bigint`,
		"disabled by the player and then deleted": `WITH a AS (
			INSERT INTO audit_log (tenant_id, actor_user_id, action) SELECT tenant_id, id, 'auth.disable' FROM project_players WHERE id = $1)
			UPDATE project_players SET disabled_at = now() WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newPurgedWorld(t)
			_, player := customTokenLogin(t, w.url, banPageKey, w.priv, "person-1")
			w.exec(disable, player)
			w.deleteAndPurge(player)

			assert.Equal(t, []int{0, http.StatusOK}, []int{countSQL(t, w.c, `SELECT count(*) FROM purged_player_identities`), w.signIn()})
		})
	}
}

func TestPurge_should_store_no_plain_id(t *testing.T) {
	w := newPurgedWorld(t)
	_, player := customTokenLogin(t, w.url, banPageKey, w.priv, "person-1")
	w.exec(`UPDATE project_players SET disabled_at = now() - interval '40 days' WHERE id = $1`, player)
	w.deleteAndPurge(player)

	var row string
	require.NoError(t, w.c.bootstrapPool.QueryRow(t.Context(), `SELECT i::text || encode(i.identity_hash, 'escape') FROM purged_player_identities i`).Scan(&row))
	assert.False(t, strings.Contains(row, "person-1"), row)
}

func TestBansPage_forms_should_refuse_a_ban_that_does_not_exist(t *testing.T) {
	w := newPurgedWorld(t)

	assert.Equal(t, []int{404, 404, 400, 400, 404}, []int{
		w.lift("account", "0190a5a0-0000-7000-8000-000000000000"),
		w.lift("player", "999999"),
		w.lift("account", "not-an-id"),
		w.lift("other", "1"),
		w.post("/999999/ban", url.Values{"ban": {"true"}}),
	})
}

func TestBansPage_should_not_lift_a_ban_of_another_tenant(t *testing.T) {
	w := newPurgedWorld(t)
	other, otherProject := seedTenantWithAPIKey(t, w.c.bootstrapPool, 0, "ban-other")
	w.exec(`INSERT INTO player_accounts (id, email) VALUES ('0190a5a0-0000-7000-8000-000000000001', 'x@example.test')`)
	w.exec(`INSERT INTO tenant_player_bans (tenant_id, player_account_id) VALUES ($1, '0190a5a0-0000-7000-8000-000000000001')`, other)
	w.exec(`INSERT INTO purged_player_identities (tenant_id, project_id, player_id, identity_hash) VALUES ($1, $2, 77, '\x01')`, other, otherProject)

	page := getWithCookie(t, w.base()+"/bans", w.cookie)
	got := []int{w.lift("account", "0190a5a0-0000-7000-8000-000000000001"), w.lift("player", "77")}

	assert.Equal(t, []int{404, 404}, got)
	assert.NotContains(t, page, "x@example.test")
	assert.NotContains(t, page, "Player 77")
}

// An admin disabled the player, the person deleted it, the purge ran. Later
// an admin invites the same address again.
func TestInvite_after_a_purge_should_let_in_only_a_player_that_can_sign_in(t *testing.T) {
	const email = "person@example.test"
	for name, disabled := range map[string]bool{"control: not disabled": false, "disabled before the purge": true} {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, banPageKey)
			adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
			seedControlPanelMembership(t, c, adminID, tenantID, "admin")
			srv, rec := newControlPanelAndPlayerServer(t, c)
			w := &purgedWorld{t: t, c: c, url: srv.URL}
			p := signupVerifiedPlayer(t, srv.URL, banPageKey, rec, email, linkOwnerPW)
			if disabled {
				w.exec(`UPDATE project_players SET disabled_at = now() - interval '40 days' WHERE id = $1`, p.PlayerID)
			}
			w.deleteAndPurge(p.PlayerID)
			cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")

			accept := invitePlayerAndTryAccept(t, srv.URL, rec, cookie, csrf, tenantID, projectID, email, linkOwnerPW)
			mails := len(rec.Snapshot())
			resp, body := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset", banPageKey, map[string]string{"email": email})
			require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
			status := 0
			if sent := rec.Snapshot(); len(sent) > mails {
				code := extractVerifyToken(t, sent[len(sent)-1].Body)
				resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/password-reset/confirm", banPageKey,
					map[string]string{"email": email, "code": code, "new_password": linkOwnerPW})
				require.Less(t, resp.StatusCode, 500, string(body))
				resp, body = doJSON(t, http.MethodPost, srv.URL+"/v1/auth/login", banPageKey, map[string]string{"email": email, "password": linkOwnerPW})
				status = resp.StatusCode
			}

			want := []int{http.StatusSeeOther, http.StatusOK}
			if disabled {
				want = []int{http.StatusForbidden, 0}
			}
			assert.Equal(t, want, []int{accept.StatusCode, status}, string(body))
		})
	}
}

// A cheater asks for deletion before the admin acts. The admin can still
// disable the player, and then the purge keeps the person out.
func TestDisable_should_keep_out_a_player_that_asked_for_deletion_first(t *testing.T) {
	w := newPurgedWorld(t)
	_, player := customTokenLogin(t, w.url, banPageKey, w.priv, "person-1")
	w.exec(`UPDATE project_players SET delete_requested_at = now() - interval '31 days', disabled_at = now() - interval '31 days' WHERE id = $1`, player)

	disabled := w.post(fmt.Sprintf("/%d/disable", player), url.Values{"enable": {"false"}})
	enabled := w.post(fmt.Sprintf("/%d/disable", player), url.Values{"enable": {"true"}})
	require.NoError(t, jobs.SweepDuePlayerDeletes(t.Context(), db.NewPool(w.c.appPool), 720*time.Hour, time.Now()))
	require.Zero(t, countSQL(t, w.c, `SELECT count(*) FROM project_players WHERE id = $1`, player))

	assert.Equal(t, []int{http.StatusSeeOther, http.StatusConflict, http.StatusForbidden}, []int{disabled, enabled, w.signIn()})
}

// During an update, a server of the previous release can purge a player. It
// keeps no hash, so the block must be there before the purge.
func TestPurge_by_the_old_release_should_keep_a_blocked_person_out(t *testing.T) {
	block := map[string]func(w *purgedWorld, player int64){
		"banned after the delete request": func(w *purgedWorld, player int64) {
			linkPlayerAccountReturningID(w.t, w.c, player)
			require.Equal(w.t, http.StatusSeeOther, w.post(fmt.Sprintf("/%d/ban", player), url.Values{"ban": {"true"}}))
		},
		"disabled after the delete request": func(w *purgedWorld, player int64) {
			require.Equal(w.t, http.StatusSeeOther, w.post(fmt.Sprintf("/%d/disable", player), url.Values{"enable": {"false"}}))
		},
	}
	for name, act := range block {
		t.Run(name, func(t *testing.T) {
			w := newPurgedWorld(t)
			_, player := customTokenLogin(t, w.url, banPageKey, w.priv, "person-1")
			w.exec(`UPDATE project_players SET delete_requested_at = now() - interval '31 days', disabled_at = now() - interval '31 days' WHERE id = $1`, player)

			act(w, player)
			w.exec(`DELETE FROM project_players WHERE id = $1`, player)

			assert.Equal(t, http.StatusForbidden, w.signIn())
		})
	}
}

// The hash of a player who waits for deletion must not stay when the player
// stays.
func TestEnable_should_let_a_player_in_whose_deletion_was_cancelled(t *testing.T) {
	w := newPurgedWorld(t)
	_, player := customTokenLogin(t, w.url, banPageKey, w.priv, "person-1")
	w.exec(`UPDATE project_players SET delete_requested_at = now() - interval '1 day', disabled_at = now() - interval '1 day' WHERE id = $1`, player)
	path := fmt.Sprintf("/%d/disable", player)
	require.Equal(t, http.StatusSeeOther, w.post(path, url.Values{"enable": {"false"}}))
	require.Equal(t, 1, countSQL(t, w.c, `SELECT count(*) FROM purged_player_identities`))
	assert.NotContains(t, getWithCookie(t, w.base()+"/bans", w.cookie), fmt.Sprintf("Player %d", player))
	w.exec(`UPDATE project_players SET delete_requested_at = NULL WHERE id = $1`, player)

	require.Equal(t, http.StatusSeeOther, w.post(path, url.Values{"enable": {"true"}}))

	assert.Equal(t, http.StatusOK, w.signIn())
}

// The block can also come first and the delete request later.
func TestDeleteRequest_of_a_blocked_player_should_keep_the_hash_before_the_purge(t *testing.T) {
	const sqlBan = `INSERT INTO tenant_player_bans (tenant_id, player_account_id) SELECT tenant_id, player_account_id FROM project_players WHERE id = $1`
	ways := map[string]func(w *purgedWorld, token string, player int64){
		"an admin disables and then deletes": func(w *purgedWorld, _ string, player int64) {
			require.Equal(w.t, http.StatusSeeOther, w.post(fmt.Sprintf("/%d/disable", player), url.Values{"enable": {"false"}}))
			require.Equal(w.t, http.StatusSeeOther, w.post(fmt.Sprintf("/%d/request-delete", player), url.Values{}))
		},
		// The ban is only in the database: this server did not hear of it yet.
		"a banned player deletes in the game": func(w *purgedWorld, token string, player int64) {
			linkPlayerAccountReturningID(w.t, w.c, player)
			w.exec(sqlBan, player)
			resp, body := authedReq(w.t, http.MethodPost, w.url+"/v1/auth/delete", banPageKey, token, map[string]string{})
			require.Equal(w.t, http.StatusOK, resp.StatusCode, string(body))
		},
		"a banned player deletes on the player site": func(w *purgedWorld, _ string, player int64) {
			seedVerifiedPlayerAccount(w.t, w.c, "person@example.test", "accountpass1")
			w.exec(`UPDATE project_players SET player_account_id = (SELECT id FROM player_accounts WHERE email = 'person@example.test') WHERE id = $1`, player)
			w.exec(sqlBan, player)
			account := playerAccountClient(w.t, w.url, "person@example.test", "accountpass1")
			path := fmt.Sprintf("%s/v1/players/account/projects/%d/delete", w.url, player)
			_, page := getPage(w.t, account, path)
			status, _ := postAccountForm(w.t, account, path, url.Values{"_csrf": {extractCSRFFromForm(w.t, page)}})
			require.Equal(w.t, http.StatusSeeOther, status)
		},
	}
	for name, act := range ways {
		t.Run(name, func(t *testing.T) {
			w := newPurgedWorld(t)
			token, player := customTokenLogin(t, w.url, banPageKey, w.priv, "person-1")

			act(w, token, player)
			w.exec(`DELETE FROM project_players WHERE id = $1`, player)

			assert.Equal(t, http.StatusForbidden, w.signIn())
		})
	}
}
