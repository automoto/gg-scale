//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/mailer"
)

// Replays of the counterexamples of specs/quint/account_link.qnt: the link
// between a player and a player account. A game client is not trusted, so
// each test looks at what a game client holds after its requests.

const (
	linkOwnerMail  = "owner@example.test"
	linkOwnerPW    = "owner-password-1"
	linkFriendMail = "friend-of-owner@example.test"
	linkClientPW   = "client-password-2"
	linkNewMail    = "new-person@example.test"
)

// linkGame is one game and its server.
type linkGame struct {
	c                   *cluster
	url, key            string
	rec                 *mailer.Recorder
	tenantID, projectID int64
}

// mailedCodeSince returns the code of the newest verification mail after the
// first n mails. false: no such mail has a code.
func mailedCodeSince(t *testing.T, rec *mailer.Recorder, n int) (string, bool) {
	t.Helper()
	sent := rec.Snapshot()
	for i := len(sent) - 1; i >= n; i-- {
		if strings.Contains(sent[i].Body, "code is ") {
			return extractVerifyToken(t, sent[i].Body), true
		}
	}
	return "", false
}

// accessTokenFor signs in with an address and a password. It returns "" when
// the sign-in is refused.
func accessTokenFor(t *testing.T, srvURL, apiKey, email, password string) string {
	t.Helper()
	resp, body := doJSON(t, http.MethodPost, srvURL+"/v1/auth/login", apiKey,
		map[string]string{"email": email, "password": password})
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var s authSession
	require.NoError(t, json.Unmarshal(body, &s))
	return s.AccessToken
}

// friendListsFor returns the answers of GET /v1/friends for each session.
func friendListsFor(t *testing.T, srvURL, apiKey string, tokens ...string) string {
	t.Helper()
	var seen strings.Builder
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		_, body := authedReq(t, http.MethodGet, srvURL+"/v1/friends?status=accepted", apiKey, tok, nil)
		seen.Write(body)
	}
	return seen.String()
}

// seedAccountWithFriend makes the player account of the owner of the address,
// as a sign-up on the player website does, with one accepted friend.
func seedAccountWithFriend(t *testing.T, c *cluster) {
	t.Helper()
	seedVerifiedPlayerAccount(t, c, linkOwnerMail, linkOwnerPW)
	seedVerifiedPlayerAccount(t, c, linkFriendMail, "friend-password-3")
	_, err := c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO friend_edges (from_account_id, to_account_id, status)
		 SELECT o.id, f.id, 'accepted' FROM player_accounts o, player_accounts f
		 WHERE o.email = $1 AND f.email = $2`, linkOwnerMail, linkFriendMail)
	require.NoError(t, err)
}

// A linkFlow is the requests of a game client that gets one code for an
// address typed. It returns the sessions that the client holds after them.
// The last one is the sign-in with the address, "" when that is refused. A
// flow requires no success: a correct server can refuse each request.
type linkFlow func(t *testing.T, g linkGame, email, password string) []string

// requireFlowWorks runs the flow for a new address with no account and no
// ban. A person with such an address must get a player, so a flow that gives
// no session here is broken, and its other result means nothing.
func requireFlowWorks(t *testing.T, flow linkFlow, g linkGame) {
	t.Helper()
	sessions := flow(t, g, linkNewMail, linkClientPW)
	require.NotEmpty(t, sessions, "the flow sent no code for a new address")
	require.NotEmpty(t, sessions[len(sessions)-1], "a person with a new address must get a player")
}

// signUpAndVerify is the sign-up flow of a game client that gets the code
// typed: signup, then verify with no session.
func signUpAndVerify(t *testing.T, g linkGame, email, password string) []string {
	t.Helper()
	mails := len(g.rec.Snapshot())
	doJSON(t, http.MethodPost, g.url+"/v1/auth/signup", g.key, map[string]string{"email": email, "password": password})
	code, ok := mailedCodeSince(t, g.rec, mails)
	if !ok {
		return nil
	}
	status, _ := verifyEmail(t, g.url, g.key, "", email, code, password)
	t.Logf("sign-up of %s: verify %d", email, status)
	return []string{accessTokenFor(t, g.url, g.key, email, password)}
}

// linkAndVerify is the link flow: an anonymous player asks for the address,
// then verifies with its session.
func linkAndVerify(t *testing.T, g linkGame, email, password string) []string {
	t.Helper()
	tok, _ := anonymousLoginWithID(t, g.url, g.key)
	mails := len(g.rec.Snapshot())
	linkEmail(t, g.url, g.key, tok, email, password)
	code, ok := mailedCodeSince(t, g.rec, mails)
	if !ok {
		return []string{tok}
	}
	status, _ := verifyEmail(t, g.url, g.key, tok, email, code, password)
	t.Logf("link of %s: verify %d", email, status)
	return []string{tok, accessTokenFor(t, g.url, g.key, email, password)}
}

// seedOldPlayer makes a player as a release from before verify linked
// accounts left it: a proven address, a password and no account. No route
// makes such a row now, and no migration gives it a link.
func seedOldPlayer(t *testing.T, c *cluster, tenantID, projectID int64, email, password string) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(context.Background(),
		`INSERT INTO project_players (tenant_id, project_id, external_id, email, password_hash, email_verified_at)
		 VALUES ($1, $2, $3, $4, $5, now())`, tenantID, projectID, "user_"+email, email, hash)
	require.NoError(t, err)
}

// changeEmailAndVerify is the email change flow: a player that has a password
// asks for the address in its profile, then verifies with its session and its
// password. The player has no account: a row of a release from before verify
// linked accounts.
func changeEmailAndVerify(t *testing.T, g linkGame, email, password string) []string {
	t.Helper()
	oldMail := "old-" + email
	seedOldPlayer(t, g.c, g.tenantID, g.projectID, oldMail, password)
	tok := loginPlayer(t, g.url, g.key, oldMail, password).AccessToken
	mails := len(g.rec.Snapshot())
	patchEmail(t, g.url, g.key, tok, email)
	code, ok := mailedCodeSince(t, g.rec, mails)
	if !ok {
		return []string{tok}
	}
	status, _ := verifyEmail(t, g.url, g.key, tok, email, code, password)
	t.Logf("email change to %s: verify %d", email, status)
	return []string{tok, accessTokenFor(t, g.url, g.key, email, password)}
}

// Rule 1. A person has a player account with a friend. A game of another
// studio gets one code for the address of that person typed. The game client
// must not get a session that reads the friend list of that account.
func TestAccountLink_a_code_typed_in_a_game_should_not_open_an_account_that_exists(t *testing.T) {
	flows := map[string]linkFlow{
		"sign_up":      signUpAndVerify,
		"link_email":   linkAndVerify,
		"email_change": changeEmailAndVerify,
	}
	for name, flow := range flows {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			seedAccountWithFriend(t, c)
			tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "other-studio")
			srv, rec := newEmailServer(t, c)
			game := linkGame{c: c, url: srv.URL, key: "other-studio", rec: rec, tenantID: tenantID, projectID: projectID}
			requireFlowWorks(t, flow, game)

			sessions := flow(t, game, linkOwnerMail, linkClientPW)

			assert.NotContains(t, friendListsFor(t, game.url, game.key, sessions...), linkFriendMail,
				"the game client reads the friends of an account whose owner did not agree to the link")
		})
	}
}

// blockedRequests counts the queries of the test database that wait for a
// lock.
func blockedRequests(t *testing.T, c *cluster) int {
	t.Helper()
	return countSQL(t, c, `SELECT count(*) FROM pg_stat_activity
		 WHERE datname = current_database() AND wait_event_type = 'Lock'`)
}

// waitingQueries returns the first line of each query of the test database
// that waits for a lock. For a query of sqlc that line is its name.
func waitingQueries(t *testing.T, c *cluster) []string {
	t.Helper()
	rows, err := c.bootstrapPool.Query(context.Background(),
		`SELECT split_part(query, E'\n', 1) FROM pg_stat_activity
		 WHERE datname = current_database() AND wait_event_type = 'Lock' ORDER BY query_start`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		out = append(out, line)
	}
	require.NoError(t, rows.Err())
	return out
}

// waitBlockedOrDone waits until n requests wait for a lock, or until the
// request that reports on done has an answer. It returns that answer and
// true when the request ended.
func waitBlockedOrDone(t *testing.T, c *cluster, n int, done <-chan int) (int, bool) {
	t.Helper()
	status, ended := 0, false
	require.Eventually(t, func() bool {
		select {
		case status = <-done:
			ended = true
			return true
		default:
			return blockedRequests(t, c) >= n
		}
	}, 30*time.Second, 20*time.Millisecond, "the request did not wait for the lock and did not end")
	return status, ended
}

// goVerify sends a verify and reports the status on the channel. token is
// the session of the request, "" for a verify with no session.
func goVerify(t *testing.T, srvURL, apiKey, token, email, code, password string) <-chan int {
	t.Helper()
	done := make(chan int, 1)
	go func() {
		status, _ := verifyEmail(t, srvURL, apiKey, token, email, code, password)
		done <- status
	}()
	return done
}

// holdTenantRow opens a transaction that locks the row of the tenant. A
// verify with no session then stops at its last statement
// (ReserveTenantPlayerSlot), after its account and player statements.
func holdTenantRow(t *testing.T, c *cluster, tenantID int64) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := c.bootstrapPool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `UPDATE tenants SET player_count = player_count WHERE id = $1`, tenantID)
	require.NoError(t, err)
	return tx
}

// Rule 1, two requests at the same time. Two games of two studios verify one
// new address. The second request waits for the account row that the first
// request inserted. It must not link its player to that account.
func TestAccountLink_two_verifies_at_the_same_time_should_not_share_one_new_account(t *testing.T) {
	c := startCluster(t)
	firstTenant, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "first-studio")
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "second-studio")
	srv, rec := newEmailServer(t, c)
	signupEmail(t, srv.URL, "first-studio", linkOwnerMail, linkOwnerPW)
	firstCode := latestVerifyCode(t, rec)
	signupEmail(t, srv.URL, "second-studio", linkOwnerMail, linkClientPW)
	secondCode := latestVerifyCode(t, rec)
	hold := holdTenantRow(t, c, firstTenant)

	first := goVerify(t, srv.URL, "first-studio", "", linkOwnerMail, firstCode, linkOwnerPW)
	_, firstEnded := waitBlockedOrDone(t, c, 1, first)
	second := goVerify(t, srv.URL, "second-studio", "", linkOwnerMail, secondCode, linkClientPW)
	_, secondEnded := waitBlockedOrDone(t, c, 2, second)
	t.Logf("the requests that wait for a lock: %q", waitingQueries(t, c))
	require.NoError(t, hold.Commit(context.Background()))
	if !firstEnded {
		<-first
	}
	if !secondEnded {
		<-second
	}

	linked := countSQL(t, c, `SELECT count(*) FROM project_players p
		 JOIN player_accounts a ON a.id = p.player_account_id WHERE a.email = $1`, linkOwnerMail)
	assert.LessOrEqual(t, linked, 1, "two game clients hold a player of one account, and each made its request alone")
}

// banRequest sends the ban of the player account of a player in the tenant,
// as a control panel user of the studio does. It returns the status.
func banRequest(t *testing.T, srvURL string, cookie *http.Cookie, csrf string, tenantID, projectID, playerID int64) int {
	t.Helper()
	target := srvURL + "/v1/control-panel" + playerDeleteBase(tenantID, projectID, playerID) + "/ban"
	resp := postForm(t, noRedirectClient(), target, url.Values{"_csrf": {csrf}, "ban": {"true"}}, cookie)
	resp.Body.Close()
	return resp.StatusCode
}

// banInControlPanel sends the ban and requires that the control panel
// accepts it.
func banInControlPanel(t *testing.T, srvURL string, cookie *http.Cookie, csrf string, tenantID, projectID, playerID int64) {
	t.Helper()
	require.Equal(t, http.StatusSeeOther, banRequest(t, srvURL, cookie, csrf, tenantID, projectID, playerID))
}

// lockPlayerRow opens a transaction that locks the row of a player. The
// caller ends it with Rollback.
func lockPlayerRow(t *testing.T, c *cluster, playerID int64) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := c.bootstrapPool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `SELECT 1 FROM project_players WHERE id = $1 FOR UPDATE`, playerID)
	require.NoError(t, err)
	return tx
}

// playersUnderBan counts the players of the tenant, other than the first
// player, that have the address as a proven email or have the link to the
// account of the first player.
func playersUnderBan(t *testing.T, c *cluster, tenantID, firstPlayer int64, email string) int {
	t.Helper()
	return countSQL(t, c, `SELECT count(*) FROM project_players p
		 WHERE p.tenant_id = $1 AND p.id <> $2
		   AND ((p.email = $3 AND p.email_verified_at IS NOT NULL)
		     OR p.player_account_id = (SELECT player_account_id FROM project_players WHERE id = $2))`,
		tenantID, firstPlayer, email)
}

// Rule 2. A studio bans the player account of a person in its tenant. The
// person then proves the address in another game of the tenant. The tenant
// must get no other player with that address or with the link to that account.
func TestAccountLink_a_banned_person_should_get_no_other_player_of_the_tenant(t *testing.T) {
	flows := map[string]linkFlow{
		"sign_up":    signUpAndVerify,
		"link_email": linkAndVerify,
	}
	for name, flow := range flows {
		t.Run(name, func(t *testing.T) {
			c := startCluster(t)
			tenantID, firstProject := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "first-game")
			secondProject := seedProjectWithAPIKey(t, c, tenantID, "second-game")
			adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
			seedControlPanelMembership(t, c, adminID, tenantID, "admin")
			srv, rec := newControlPanelAndPlayerServer(t, c)
			first := signupVerifiedPlayer(t, srv.URL, "first-game", rec, linkOwnerMail, linkOwnerPW)
			cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")
			banInControlPanel(t, srv.URL, cookie, csrf, tenantID, firstProject, first.PlayerID)
			second := linkGame{c: c, url: srv.URL, key: "second-game", rec: rec, tenantID: tenantID, projectID: secondProject}
			requireFlowWorks(t, flow, second)

			flow(t, second, linkOwnerMail, linkClientPW)

			assert.Zero(t, playersUnderBan(t, c, tenantID, first.PlayerID, linkOwnerMail),
				"a banned person got another player of the tenant with the address or the link")
		})
	}
}

// Rule 2, the ban commits between two statements of a verify. The verify of
// the banned person in the second game stops at its last statement. The ban
// commits. The verify then commits its proof and its link.
func TestAccountLink_a_ban_that_arrives_during_a_verify_should_stop_the_proof(t *testing.T) {
	t.Skip("known gap: verify reads no ban, so a ban that commits while a verify runs does not stop the proof and the link. See specs/quint/README.md.")
	c := startCluster(t)
	tenantID, firstProject := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "first-game")
	seedProjectWithAPIKey(t, c, tenantID, "second-game")
	adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	first := signupVerifiedPlayer(t, srv.URL, "first-game", rec, linkOwnerMail, linkOwnerPW)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")
	signupEmail(t, srv.URL, "second-game", linkOwnerMail, linkClientPW)
	code := latestVerifyCode(t, rec)
	hold := holdTenantRow(t, c, tenantID)

	verify := goVerify(t, srv.URL, "second-game", "", linkOwnerMail, code, linkClientPW)
	_, ended := waitBlockedOrDone(t, c, 1, verify)
	t.Logf("the requests that wait for a lock: %q", waitingQueries(t, c))
	banInControlPanel(t, srv.URL, cookie, csrf, tenantID, firstProject, first.PlayerID)
	require.NoError(t, hold.Commit(context.Background()))
	if !ended {
		<-verify
	}

	assert.Zero(t, playersUnderBan(t, c, tenantID, first.PlayerID, linkOwnerMail),
		"a proof and a link committed after the ban")
}

// Rule 2, the ban commits between the ban check and the link of an invite
// accept. The person has a player in the first game. The studio sent a link
// invite for a player of the second game, and bans the account while the
// person accepts. The player of the second game must not get the link.
func TestAccountLink_a_ban_that_arrives_during_an_invite_accept_should_stop_the_link(t *testing.T) {
	t.Skip("known gap: the accept of an invite reads the ban and writes the link in two statements, so a ban that commits between them does not stop the link. See specs/quint/README.md.")
	c := startCluster(t)
	tenantID, firstProject := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "first-game")
	secondProject := seedProjectWithAPIKey(t, c, tenantID, "second-game")
	adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	first := signupVerifiedPlayer(t, srv.URL, "first-game", rec, linkOwnerMail, linkOwnerPW)
	_, playerID := anonymousLoginWithID(t, srv.URL, "second-game")
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")
	resp := postLink(t, srv.URL, cookie, csrf, tenantID, secondProject, playerID, linkOwnerMail)
	resp.Body.Close()
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	sent := rec.Snapshot()
	inviteMail := sent[len(sent)-1].Body
	// A lock on the row of the player: the accept reads no ban, and then waits
	// at its link statement.
	hold := lockPlayerRow(t, c, playerID)

	accept := make(chan int, 1)
	go func() {
		status, _ := acceptInvite(t, srv.URL, inviteMail)
		accept <- status
	}()
	_, ended := waitBlockedOrDone(t, c, 1, accept)
	t.Logf("the requests that wait for a lock: %q", waitingQueries(t, c))
	banInControlPanel(t, srv.URL, cookie, csrf, tenantID, firstProject, first.PlayerID)
	require.NoError(t, hold.Rollback(context.Background()))
	if !ended {
		<-accept
	}

	assert.Zero(t, playersUnderBan(t, c, tenantID, first.PlayerID, linkOwnerMail),
		"the accept linked a player to an account that is banned in the tenant")
}

// Rule 2, the link commits while the ban runs. The ban waits in the statement
// that ends the sessions of the players of the tenant that have the link. In
// that time a verify in the second game commits a link for a player that has
// a session. After the ban, that session must get no answer.
func TestAccountLink_a_ban_should_end_the_session_of_a_player_that_got_its_link_while_the_ban_ran(t *testing.T) {
	c := startCluster(t)
	tenantID, firstProject := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "first-game")
	seedProjectWithAPIKey(t, c, tenantID, "second-game")
	adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	first := signupVerifiedPlayer(t, srv.URL, "first-game", rec, linkOwnerMail, linkOwnerPW)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")
	tok, _ := anonymousLoginWithID(t, srv.URL, "second-game")
	linkEmail(t, srv.URL, "second-game", tok, linkOwnerMail, linkClientPW)
	code := latestVerifyCode(t, rec)
	// A lock on the row of the first player: the ban reads the players that
	// have the link, and then waits for this row.
	hold := lockPlayerRow(t, c, first.PlayerID)

	ban := make(chan int, 1)
	go func() { ban <- banRequest(t, srv.URL, cookie, csrf, tenantID, firstProject, first.PlayerID) }()
	_, banEnded := waitBlockedOrDone(t, c, 1, ban)
	verify := goVerify(t, srv.URL, "second-game", tok, linkOwnerMail, code, linkClientPW)
	_, verifyEnded := waitBlockedOrDone(t, c, 2, verify)
	t.Logf("the requests that wait for a lock: %q", waitingQueries(t, c))
	require.NoError(t, hold.Rollback(context.Background()))
	if !banEnded {
		<-ban
	}
	if !verifyEnded {
		<-verify
	}

	resp, _ := authedReq(t, http.MethodGet, srv.URL+"/v1/friends", "second-game", tok, nil)
	assert.NotEqual(t, http.StatusOK, resp.StatusCode,
		"after the ban, a session of a player with the link to the banned account still gets an answer")
}

// Rule 2, a player that has the address and no link. The ban reads the link
// of a player. A player of the tenant from an old release has the address of
// the banned account, a password and no link. The banned person must not
// sign in to it.
func TestAccountLink_a_ban_should_stop_each_player_of_the_tenant_that_has_the_address(t *testing.T) {
	t.Skip("known gap: a ban applies to a player through its link, so a player of the tenant that has the address of the banned account and no link still signs in. See specs/quint/README.md.")
	c := startCluster(t)
	tenantID, firstProject := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "first-game")
	secondProject := seedProjectWithAPIKey(t, c, tenantID, "second-game")
	adminID := seedControlPanelUser(t, c, "admin@example.test", "correct-horse-battery-staple", false)
	seedControlPanelMembership(t, c, adminID, tenantID, "admin")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	seedOldPlayer(t, c, tenantID, secondProject, linkOwnerMail, linkClientPW)
	first := signupVerifiedPlayer(t, srv.URL, "first-game", rec, linkOwnerMail, linkOwnerPW)
	cookie, csrf := controlPanelLoginCookieAndCSRF(t, srv.URL, "admin@example.test", "correct-horse-battery-staple")
	banInControlPanel(t, srv.URL, cookie, csrf, tenantID, firstProject, first.PlayerID)

	status := loginStatus(t, srv.URL, "second-game", linkOwnerMail, linkClientPW)

	assert.NotEqual(t, http.StatusOK, status,
		"a banned person signed in to a player of the tenant that has the address of the banned account")
}

// After a game verify claimed a row of the player website, no verify on the
// player website for that row ends with a session. The person signed up on
// the player website and in a game with one address. The game verify stops
// at its last statement, after its claim. The website verify reads the row,
// and then waits for the row at its second statement. The game verify
// commits, and the website verify continues.
func TestAccountLink_a_website_verify_should_give_no_session_after_a_game_verify_claimed_the_row(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "some-game")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	base := srv.URL + "/v1/players/account"
	// A verify on the player website for a row that no request claimed must
	// give a session.
	other := jarClient(t)
	postAccountVerifyCode(t, other, base, websiteSignUp(t, other, base, rec, linkNewMail))
	require.True(t, hasWebsiteSession(t, other, base), "a verify on the player website must give a session")
	browser := jarClient(t)
	websiteCode := websiteSignUp(t, browser, base, rec, linkOwnerMail)
	form := url.Values{"_csrf": {getPlayerCSRF(t, browser, base+"/verify")}, "code": {websiteCode}}
	signupEmail(t, srv.URL, "some-game", linkOwnerMail, linkClientPW)
	gameCode := latestVerifyCode(t, rec)
	hold := holdTenantRow(t, c, tenantID)

	game := goVerify(t, srv.URL, "some-game", "", linkOwnerMail, gameCode, linkClientPW)
	gameStatus, gameEnded := waitBlockedOrDone(t, c, 1, game)
	website := make(chan int, 1)
	go func() {
		status := 0
		if resp, err := browser.PostForm(base+"/verify", form); err == nil {
			resp.Body.Close()
			status = resp.StatusCode
		}
		website <- status
	}()
	_, websiteEnded := waitBlockedOrDone(t, c, 2, website)
	t.Logf("the requests that wait for a lock: %q", waitingQueries(t, c))
	require.NoError(t, hold.Commit(context.Background()))
	if !gameEnded {
		gameStatus = <-game
	}
	if !websiteEnded {
		<-website
	}
	require.Equal(t, http.StatusOK, gameStatus, "the game verify must claim the row")

	assert.False(t, hasWebsiteSession(t, browser, base),
		"the website verify gave a session for a row that a game verify claimed")
}

// websiteSignUp signs up on the player website with the browser. It returns
// the code of the mail.
func websiteSignUp(t *testing.T, browser *http.Client, base string, rec *mailer.Recorder, email string) string {
	t.Helper()
	mails := len(rec.Snapshot())
	resp, err := browser.PostForm(base+"/signup", url.Values{
		"_csrf": {getPlayerCSRF(t, browser, base+"/signup")}, "email": {email},
		"password": {linkOwnerPW}, "display_name": {"Person"},
	})
	require.NoError(t, err)
	resp.Body.Close()
	code, ok := mailedCodeSince(t, rec, mails)
	require.True(t, ok, "the player website sent no code")
	return code
}

// hasWebsiteSession tells if the browser has a session of the player
// website: the account page answers 200 only with a session.
func hasWebsiteSession(t *testing.T, browser *http.Client, base string) bool {
	t.Helper()
	home, err := browser.Get(base + "/")
	require.NoError(t, err)
	home.Body.Close()
	return home.StatusCode == http.StatusOK
}

// websiteLogin signs in on the player website with a new browser. It tells
// if that browser then has a session.
func websiteLogin(t *testing.T, base, email, password string) bool {
	t.Helper()
	browser := jarClient(t)
	resp, err := browser.PostForm(base+"/login", url.Values{
		"_csrf": {getPlayerCSRF(t, browser, base+"/login")}, "email": {email}, "password": {password},
	})
	require.NoError(t, err)
	resp.Body.Close()
	return hasWebsiteSession(t, browser, base)
}

// The password of a player account is never a password that a game client
// held. A person with a new address signs up in a game and types the code.
// The game client holds the password of that sign-up. That password must not
// open the player account of the address on the player website.
func TestAccountLink_the_password_typed_in_a_game_should_not_open_the_player_website(t *testing.T) {
	t.Skip("known gap: a verify in a game gives the new player account the password that the person typed in the game client, so that password opens the player website. See specs/quint/README.md.")
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "some-game")
	srv, rec := newControlPanelAndPlayerServer(t, c)
	base := srv.URL + "/v1/players/account"
	// The password of an account that came from the player website must open
	// the player website.
	seedVerifiedPlayerAccount(t, c, linkFriendMail, linkOwnerPW)
	require.True(t, websiteLogin(t, base, linkFriendMail, linkOwnerPW), "a login on the player website must work")
	signupVerifiedPlayer(t, srv.URL, "some-game", rec, linkOwnerMail, linkClientPW)

	opened := websiteLogin(t, base, linkOwnerMail, linkClientPW)

	assert.False(t, opened, "the password that the person typed in the game opens the player website")
}
