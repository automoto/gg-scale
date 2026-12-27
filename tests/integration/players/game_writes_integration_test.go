//go:build integration

// e2e:bucket a

package players_test

// Writes of the signed-in website that do not change how the account signs
// in: games, connection addresses and friends.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkedGame makes a game player with a proven address of its own and links
// it to the account of ownerEmail.
func linkedGame(t *testing.T, raw *pgxpool.Pool) (tenantID, playerID int64) {
	t.Helper()
	ctx := context.Background()
	var projectID int64
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('studio') RETURNING id`).Scan(&tenantID))
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO projects (tenant_id, name) VALUES ($1, 'game') RETURNING id`, tenantID).Scan(&projectID))
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id, email, email_verified_at, player_account_id)
		 SELECT $1, $2, 'game-player', 'second@example.com', now(), id FROM player_accounts WHERE email = $3
		 RETURNING id`, tenantID, projectID, ownerEmail).Scan(&playerID))
	return tenantID, playerID
}

func isLinked(t *testing.T, raw *pgxpool.Pool, playerID int64) bool {
	t.Helper()
	var linked bool
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT player_account_id IS NOT NULL FROM project_players WHERE id = $1`, playerID).Scan(&linked))
	return linked
}

func gameURL(base string, playerID int64, action string) string {
	return base + accountBasePath + "/projects/" + strconv.FormatInt(playerID, 10) + "/" + action
}

// unlinkGame lets the owner unlink the game. A ban is for the account of the
// player, so it applies to the player only through this link.
func unlinkGame(t *testing.T, banned bool) (linked bool, location string) {
	t.Helper()
	srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, ownerEmail)
	tenantID, playerID := linkedGame(t, raw)
	if banned {
		_, err := raw.Exec(context.Background(),
			`INSERT INTO tenant_player_bans (tenant_id, player_account_id)
			 SELECT $1, id FROM player_accounts WHERE email = $2`, tenantID, ownerEmail)
		require.NoError(t, err)
	}
	owner, csrf := signedInBrowser(t, srv.URL, ownerEmail)
	resp, body := tfPostForm(t, owner, gameURL(srv.URL, playerID, "unlink"), url.Values{"_csrf": {csrf}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	return isLinked(t, raw, playerID), resp.Header.Get("Location")
}

func TestGameUnlink_should_be_refused_while_the_studio_bans_the_player(t *testing.T) {
	linked, location := unlinkGame(t, true)

	assert.True(t, linked, "the ban does not find the player after the unlink")
	assert.Equal(t, accountHomePath+"?flash=unlink_banned", location)
}

func TestGameUnlink_control_should_work_without_a_ban(t *testing.T) {
	linked, _ := unlinkGame(t, false)
	assert.False(t, linked)
}

// A password reset changes the account row. It must wait for an open write of
// the old session, so the write is not saved after the reset.
func TestGameWrites_should_hold_the_account_row_until_the_write_ends(t *testing.T) {
	for _, action := range []string{"unlink", "delete", "delete/cancel"} {
		t.Run(action, func(t *testing.T) {
			gate := newQueryGate("set_config('app.tenant_id'")
			srv, raw, _ := startGatedPlayers(t, gate)
			createVerifiedAccount(t, raw, ownerEmail)
			_, playerID := linkedGame(t, raw)
			owner, csrf := signedInBrowser(t, srv.URL, ownerEmail)

			done := async(owner, http.MethodPost, gameURL(srv.URL, playerID, action), url.Values{"_csrf": {csrf}}, true)
			waitReached(t, gate)
			_, err := raw.Exec(context.Background(),
				`SELECT 1 FROM player_accounts WHERE email = $1 FOR NO KEY UPDATE NOWAIT`, ownerEmail)
			gate.open()
			require.NoError(t, (<-done).err)

			var pgErr *pgconn.PgError
			require.True(t, errors.As(err, &pgErr), "the account row is free during the write")
			assert.Equal(t, "55P03", pgErr.Code)
		})
	}
}

func TestAddressWrite_should_not_be_saved_when_a_reset_runs_while_the_body_arrives(t *testing.T) {
	srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, ownerEmail)
	other, csrf := signedInBrowser(t, srv.URL, ownerEmail)

	finish := slowForm(t, other, srv.URL+accountBasePath+"/remote-addrs", csrf,
		url.Values{"addr_type": {"ip"}, "addr_value": {"8.8.4.4:7777"}})
	resetPassword(t, raw, srv.URL, ownerEmail)
	finish()

	var addr string
	require.NoError(t, raw.QueryRow(context.Background(),
		`SELECT COALESCE(remote_addr_ip_public, '') FROM player_accounts WHERE email = $1`, ownerEmail).Scan(&addr))
	assert.Empty(t, addr, "the ended session changed the address that friends connect to")
}

func TestFriendRequest_should_not_be_saved_when_a_disable_runs_while_the_body_arrives(t *testing.T) {
	const friend = "friend@example.com"
	srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
	createVerifiedAccount(t, raw, ownerEmail)
	createVerifiedAccount(t, raw, friend)
	other, csrf := signedInBrowser(t, srv.URL, ownerEmail)

	finish := slowForm(t, other, srv.URL+accountBasePath+"/friends/request", csrf, url.Values{"target": {friend}})
	disableAccount(t, raw, ownerEmail)
	finish()

	var n int
	require.NoError(t, raw.QueryRow(context.Background(), `SELECT count(*) FROM friend_edges`).Scan(&n))
	assert.Zero(t, n, "a disabled account sent a friend request")
}

// The session ends while the write waits for the account row.
func TestAccountWrites_should_be_refused_when_the_session_ends_before_the_write(t *testing.T) {
	const friend = "friend@example.com"
	routes := map[string]url.Values{
		"remote-addrs/ip-public":        {"addr_type": {"ip"}, "addr_value": {"8.8.4.4:7777"}},
		"remote-addrs/ip-public/delete": {},
		"friends/{friend}/accept":       {},
		"friends/{friend}/reject":       {},
		"friends/{friend}/unfriend":     {},
		"friends/{friend}/block":        {},
		"friends/{friend}/unblock":      {},
	}
	for route, form := range routes {
		t.Run(route, func(t *testing.T) {
			ctx := context.Background()
			srv, raw, _ := startGatedPlayers(t, newQueryGate("no query"))
			createVerifiedAccount(t, raw, ownerEmail)
			createVerifiedAccount(t, raw, friend)
			var friendID string
			require.NoError(t, raw.QueryRow(ctx, `SELECT id::text FROM player_accounts WHERE email = $1`, friend).Scan(&friendID))
			owner, csrf := signedInBrowser(t, srv.URL, ownerEmail)
			form.Set("_csrf", csrf)
			reset, err := raw.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = reset.Rollback(ctx) }()
			_, err = reset.Exec(ctx, `UPDATE player_accounts SET session_epoch = session_epoch + 1 WHERE email = $1`, ownerEmail)
			require.NoError(t, err)

			path := strings.ReplaceAll(route, "{friend}", friendID)
			done := async(owner, http.MethodPost, srv.URL+accountBasePath+"/"+path, form, false)
			waitForRowLock(t, raw)
			require.NoError(t, reset.Commit(ctx))
			answer := <-done

			require.NoError(t, answer.err)
			assert.NotContains(t, answer.answer, "flash=", "the write was saved")
		})
	}
}
