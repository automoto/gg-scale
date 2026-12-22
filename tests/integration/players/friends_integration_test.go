//go:build integration

package players_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// addFriendEdge stores a friend row from one account to another. A game client
// makes the same row for any player of its game through the game API.
func addFriendEdge(t *testing.T, raw *pgxpool.Pool, fromEmail, toEmail, status string) {
	t.Helper()
	tag, err := raw.Exec(context.Background(),
		`INSERT INTO friend_edges (from_account_id, to_account_id, status)
		 SELECT f.id, t.id, $3 FROM player_accounts f, player_accounts t
		 WHERE f.email = $1 AND t.email = $2`, fromEmail, toEmail, status)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

// createVerifiedAccount leaves the display name empty, so each label falls
// back to the email or to the fixed text.
func TestFriendsPage_should_show_the_email_only_of_a_friend_and_of_an_incoming_request(t *testing.T) {
	s := startSSOSite(t)
	for _, email := range []string{"viewer@example.com", "friend@example.com", "asker@example.com", "requested@example.com", "blocked@example.com"} {
		createVerifiedAccount(t, s.raw, email)
	}
	addFriendEdge(t, s.raw, "viewer@example.com", "friend@example.com", "accepted")
	addFriendEdge(t, s.raw, "asker@example.com", "viewer@example.com", "pending")
	addFriendEdge(t, s.raw, "viewer@example.com", "requested@example.com", "pending")
	addFriendEdge(t, s.raw, "viewer@example.com", "blocked@example.com", "blocked")
	c, _ := s.passwordSession(t, "viewer@example.com")

	resp, body := browserGet(t, c, s.url+accountBasePath+"/friends")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	t.Run("should_show_the_email_of_the_friend", func(t *testing.T) {
		assert.Contains(t, body, "friend@example.com")
	})
	t.Run("should_show_the_email_of_the_account_that_asked", func(t *testing.T) {
		assert.Contains(t, body, "asker@example.com")
	})
	t.Run("should_not_show_the_email_of_the_account_that_got_the_request", func(t *testing.T) {
		assert.NotContains(t, body, "requested@example.com")
	})
	t.Run("should_not_show_the_email_of_the_blocked_account", func(t *testing.T) {
		assert.NotContains(t, body, "blocked@example.com")
	})
	t.Run("should_show_the_fixed_text_for_the_request_and_the_block", func(t *testing.T) {
		assert.Equal(t, 2, strings.Count(body, "Player with no display name"))
	})
}

// A disabled player (suspended, or with a delete request) must not appear in
// the friend data that a game reads.
func TestResolvePlayersForAccountsInProject_should_not_return_a_disabled_player(t *testing.T) {
	_, raw := startPlayersDB(t)
	ctx := context.Background()
	createVerifiedAccount(t, raw, "live@example.com")
	createVerifiedAccount(t, raw, "disabled@example.com")
	var tenantID, projectID, livePlayerID int64
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('friends') RETURNING id`).Scan(&tenantID))
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO projects (tenant_id, name) VALUES ($1, 'friends') RETURNING id`, tenantID).Scan(&projectID))
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id, player_account_id)
		 VALUES ($1, $2, 'live', (SELECT id FROM player_accounts WHERE email = 'live@example.com')) RETURNING id`,
		tenantID, projectID).Scan(&livePlayerID))
	_, err := raw.Exec(ctx,
		`INSERT INTO project_players (tenant_id, project_id, external_id, player_account_id, disabled_at)
		 VALUES ($1, $2, 'disabled', (SELECT id FROM player_accounts WHERE email = 'disabled@example.com'), now())`,
		tenantID, projectID)
	require.NoError(t, err)
	var accountIDs []pgtype.UUID
	require.NoError(t, raw.QueryRow(ctx, `SELECT array_agg(id) FROM player_accounts`).Scan(&accountIDs))

	rows, err := sqlcgen.New(raw).ResolvePlayersForAccountsInProject(ctx, sqlcgen.ResolvePlayersForAccountsInProjectParams{
		ProjectID: projectID, AccountIds: accountIDs,
	})

	require.NoError(t, err)
	playerIDs := make([]int64, 0, len(rows))
	for _, row := range rows {
		playerIDs = append(playerIDs, row.PlayerID)
	}
	assert.Equal(t, []int64{livePlayerID}, playerIDs)
}
