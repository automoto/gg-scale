//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/party"
	"github.com/automoto/gg-scale/internal/projectadmin"
)

// socialPair is two linked players of one project.
type socialPair struct {
	c                   *cluster
	url                 string
	tenantID, projectID int64
	tokA, tokB          string
	idA, idB            int64
	accA, accB          string
}

func newSocialPair(t *testing.T) *socialPair {
	t.Helper()
	c := startCluster(t)
	p := &socialPair{c: c}
	p.tenantID, p.projectID = seedTenantWithAPIKey(t, c.bootstrapPool, 2, "k")
	p.url = newServerForCluster(t, c).URL
	p.tokA, p.idA = anonymousLoginWithID(t, p.url, "k")
	p.tokB, p.idB = anonymousLoginWithID(t, p.url, "k")
	linkPlayerAccount(t, c, p.idA)
	linkPlayerAccount(t, c, p.idB)
	p.accA, p.accB = p.account(t, p.idA), p.account(t, p.idB)
	return p
}

func (p *socialPair) account(t *testing.T, playerID int64) string {
	t.Helper()
	var acc string
	require.NoError(t, p.c.bootstrapPool.QueryRow(t.Context(),
		`SELECT player_account_id::text FROM project_players WHERE id = $1`, playerID).Scan(&acc))
	return acc
}

// friend calls POST /v1/friends/{target}/{action} and returns the status.
func (p *socialPair) friend(t *testing.T, token string, target int64, action string) int {
	t.Helper()
	resp, _ := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/friends/%d/%s", p.url, target, action), "k", token, nil)
	return resp.StatusCode
}

func (p *socialPair) edge(t *testing.T, from, to string) string {
	t.Helper()
	var status string
	err := p.c.bootstrapPool.QueryRow(t.Context(),
		`SELECT status FROM friend_edges WHERE from_account_id = $1 AND to_account_id = $2`, from, to).Scan(&status)
	if err != nil {
		require.ErrorIs(t, err, pgx.ErrNoRows)
		return "none"
	}
	return status
}

func (p *socialPair) setEdge(t *testing.T, from, to, status string) {
	t.Helper()
	_, err := p.c.bootstrapPool.Exec(t.Context(),
		`INSERT INTO friend_edges (from_account_id, to_account_id, status) VALUES ($1, $2, $3)`, from, to, status)
	require.NoError(t, err)
}

type friendItem struct {
	AccountID string `json:"account_id"`
	PlayerID  *int64 `json:"player_id"`
	Status    string `json:"status"`
}

func (p *socialPair) friends(t *testing.T, token, status string) []friendItem {
	t.Helper()
	resp, body := authedReq(t, http.MethodGet, p.url+"/v1/friends?status="+status, "k", token, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out struct {
		Items []friendItem `json:"items"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	return out.Items
}

// waitForBlockedSessions returns when n sessions of the test database wait for a
// row lock.
func waitForBlockedSessions(t *testing.T, c *cluster, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting int
		err := c.bootstrapPool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		return err == nil && waiting >= n
	}, 10*time.Second, 10*time.Millisecond, "%d sessions should wait for a lock", n)
}

// ---- a request that is open while the block commits ----

func TestFriendBlock_should_stop_a_request_that_is_open_when_the_block_commits(t *testing.T) {
	p := newSocialPair(t)
	// The open transaction holds the key of the edge B->A, so the request of B
	// stops between its block check and its insert. The block of A then waits
	// for the request.
	hold, err := p.c.bootstrapPool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(context.Background()) }()
	_, err = hold.Exec(t.Context(),
		`INSERT INTO friend_edges (from_account_id, to_account_id, status) VALUES ($1, $2, 'pending')`, p.accB, p.accA)
	require.NoError(t, err)
	request := make(chan int, 1)
	go func() { request <- p.friend(t, p.tokB, p.idA, "request") }()
	waitForBlockedSessions(t, p.c, 1)

	block := make(chan int, 1)
	go func() { block <- p.friend(t, p.tokA, p.idB, "block") }()
	waitForBlockedSessions(t, p.c, 2)
	require.NoError(t, hold.Rollback(t.Context()))
	<-request
	require.Equal(t, http.StatusOK, <-block)

	require.Equal(t, "blocked", p.edge(t, p.accA, p.accB))
	assert.Equal(t, "none", p.edge(t, p.accB, p.accA), "the blocked player must have no open request")
	assert.Empty(t, p.friends(t, p.tokA, "pending"), "the blocker must not see a request of the blocked player")
}

func TestFriendBlock_control_should_stop_a_request_that_starts_after_the_block(t *testing.T) {
	p := newSocialPair(t)
	require.Equal(t, http.StatusOK, p.friend(t, p.tokA, p.idB, "block"))

	status := p.friend(t, p.tokB, p.idA, "request")

	assert.Equal(t, []any{http.StatusNotFound, "none"}, []any{status, p.edge(t, p.accB, p.accA)})
}

// ---- requests that cross ----

func TestFriendRequest_should_give_one_friendship_when_two_requests_cross(t *testing.T) {
	p := newSocialPair(t)
	require.Equal(t, http.StatusOK, p.friend(t, p.tokA, p.idB, "request"))
	require.Equal(t, http.StatusOK, p.friend(t, p.tokB, p.idA, "request"))

	p.friend(t, p.tokA, p.idB, "accept")
	p.friend(t, p.tokB, p.idA, "accept")

	assert.Len(t, p.friends(t, p.tokA, "accepted"), 1, "A must see B one time")
}

func TestFriendRequest_should_leave_no_open_request_between_friends(t *testing.T) {
	p := newSocialPair(t)
	require.Equal(t, http.StatusOK, p.friend(t, p.tokA, p.idB, "request"))
	require.Equal(t, http.StatusOK, p.friend(t, p.tokB, p.idA, "accept"))

	p.friend(t, p.tokB, p.idA, "request")

	assert.Empty(t, p.friends(t, p.tokA, "pending"))
}

func TestFriendRequest_control_should_give_one_friendship_for_one_request(t *testing.T) {
	p := newSocialPair(t)
	require.Equal(t, http.StatusOK, p.friend(t, p.tokA, p.idB, "request"))
	require.Equal(t, http.StatusOK, p.friend(t, p.tokB, p.idA, "accept"))

	assert.Equal(t, []int{1, 0}, []int{len(p.friends(t, p.tokA, "accepted")), len(p.friends(t, p.tokA, "pending"))})
}

// ---- two blocks deadlock when the pair has two edges ----

func mutualBlockStatuses(t *testing.T, p *socialPair) []int {
	t.Helper()
	hold, err := p.c.bootstrapPool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(context.Background()) }()
	_, err = hold.Exec(t.Context(),
		`SELECT 1 FROM friend_edges WHERE from_account_id = $1 AND to_account_id = $2 FOR UPDATE`, p.accA, p.accB)
	require.NoError(t, err)
	statuses := make(chan int, 2)
	// B waits in its delete of A->B. Then A deletes B->A and waits for A->B.
	go func() { statuses <- p.friend(t, p.tokB, p.idA, "block") }()
	waitForBlockedSessions(t, p.c, 1)
	go func() { statuses <- p.friend(t, p.tokA, p.idB, "block") }()
	waitForBlockedSessions(t, p.c, 2)
	require.NoError(t, hold.Rollback(t.Context()))
	return []int{<-statuses, <-statuses}
}

func TestFriendBlock_should_not_deadlock_when_two_friends_block_each_other(t *testing.T) {
	p := newSocialPair(t)
	p.setEdge(t, p.accA, p.accB, "accepted")
	p.setEdge(t, p.accB, p.accA, "accepted")

	assert.Equal(t, []int{http.StatusOK, http.StatusOK}, mutualBlockStatuses(t, p))
}

func TestFriendBlock_control_should_not_deadlock_with_one_edge(t *testing.T) {
	p := newSocialPair(t)
	p.setEdge(t, p.accA, p.accB, "accepted")

	assert.Equal(t, []int{http.StatusOK, http.StatusOK}, mutualBlockStatuses(t, p))
}

// ---- a change of the schedule removes an overdue reset ----

func seedOverdueBoard(t *testing.T, c *cluster, tenantID, projectID int64, operator string) (int64, time.Time) {
	t.Helper()
	now := time.Now().UTC()
	boundary := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var id int64
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`INSERT INTO leaderboards (tenant_id, project_id, name, score_operator, reset_schedule, current_period, period_started_at, next_reset_at)
		 VALUES ($1, $2, 'cup', $5, 'weekly', 0, $3, $4) RETURNING id`,
		tenantID, projectID, boundary.AddDate(0, 0, -7), boundary, operator).Scan(&id))
	return id, boundary
}

func seedActor(t *testing.T, c *cluster) projectadmin.Actor {
	t.Helper()
	var id int64
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`INSERT INTO control_panel_users (email, password_hash, email_verified_at) VALUES ('dev@example.com', '\x00', now()) RETURNING id`).Scan(&id))
	return projectadmin.Actor{UserID: id}
}

func periodsAfterEdit(t *testing.T, schedule string) []int {
	t.Helper()
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 2, "k")
	boardID, _ := seedOverdueBoard(t, c, tenantID, projectID, "best")
	pool := db.NewPool(c.appPool)
	_, err := projectadmin.UpdateLeaderboard(t.Context(), pool, tenantID, projectID, boardID,
		projectadmin.LeaderboardSettings{Name: "cup-2", SortOrder: "desc", ScoreOperator: "best", ResetSchedule: schedule}, nil, seedActor(t, c))
	require.NoError(t, err)

	require.NoError(t, jobs.ResetDueLeaderboardPeriods(t.Context(), pool, time.Now()))

	var current, archived int
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`SELECT current_period, (SELECT count(*) FROM leaderboard_periods WHERE leaderboard_id = l.id) FROM leaderboards l WHERE id = $1`,
		boardID).Scan(&current, &archived))
	return []int{current, archived}
}

func TestLeaderboardUpdate_should_close_the_overdue_period_when_the_schedule_changes(t *testing.T) {
	assert.Equal(t, []int{1, 1}, periodsAfterEdit(t, "monthly"), "current period, archived periods")
}

func TestLeaderboardUpdate_control_should_close_the_overdue_period_when_only_the_name_changes(t *testing.T) {
	assert.Equal(t, []int{1, 1}, periodsAfterEdit(t, "weekly"), "current period, archived periods")
}

// ---- a score after the boundary goes into the closed period ----

func scoresByPeriod(t *testing.T, c *cluster, boardID int64) map[int]int64 {
	t.Helper()
	rows, err := c.bootstrapPool.Query(t.Context(),
		`SELECT period, score FROM leaderboard_entries WHERE leaderboard_id = $1`, boardID)
	require.NoError(t, err)
	defer rows.Close()
	out := map[int]int64{}
	for rows.Next() {
		var period int
		var score int64
		require.NoError(t, rows.Scan(&period, &score))
		out[period] = score
	}
	require.NoError(t, rows.Err())
	return out
}

func lateScore(t *testing.T, jobFirst, restored bool) map[int]int64 {
	t.Helper()
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 2, "k")
	boardID, _ := seedOverdueBoard(t, c, tenantID, projectID, "best")
	srv := newServerForCluster(t, c)
	token, playerID := anonymousLoginWithID(t, srv.URL, "k")
	_, err := c.bootstrapPool.Exec(t.Context(),
		`INSERT INTO leaderboard_entries (tenant_id, leaderboard_id, player_id, period, score, recorded_at) VALUES ($1, $2, $3, 0, 500, now() - interval '3 days')`,
		tenantID, boardID, playerID)
	require.NoError(t, err)
	pool := db.NewPool(c.appPool)
	if restored {
		actor := seedActor(t, c)
		_, err := c.bootstrapPool.Exec(t.Context(), `UPDATE leaderboards SET deleted_at = now() - interval '2 days' WHERE id = $1`, boardID)
		require.NoError(t, err)
		require.NoError(t, projectadmin.RestoreLeaderboard(t.Context(), pool, tenantID, projectID, boardID, actor))
	}
	reset := func() { require.NoError(t, jobs.ResetDueLeaderboardPeriods(t.Context(), pool, time.Now())) }
	if jobFirst {
		reset()
	}

	resp, body := submitScore(t, srv.URL, "k", token, boardID, map[string]int64{"score": 400})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	if !jobFirst {
		reset()
	}
	return scoresByPeriod(t, c, boardID)
}

func TestSubmitScore_should_count_a_score_after_the_boundary_in_the_new_period(t *testing.T) {
	assert.Equal(t, map[int]int64{0: 500, 1: 400}, lateScore(t, false, false))
}

func TestSubmitScore_should_count_a_score_after_a_restore_in_the_new_period(t *testing.T) {
	assert.Equal(t, map[int]int64{0: 500, 1: 400}, lateScore(t, false, true))
}

func TestSubmitScore_control_should_count_a_score_after_the_reset_job_in_the_new_period(t *testing.T) {
	assert.Equal(t, map[int]int64{0: 500, 1: 400}, lateScore(t, true, false))
}

func TestSubmitScore_should_close_only_the_period_of_its_own_board(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 2, "k")
	boardID, _ := seedOverdueBoard(t, c, tenantID, projectID, "best")
	var otherProject int64
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`INSERT INTO projects (tenant_id, name) VALUES ($1, 'other game') RETURNING id`, tenantID).Scan(&otherProject))
	otherBoard, _ := seedOverdueBoard(t, c, tenantID, otherProject, "best")
	srv := newServerForCluster(t, c)
	token, _ := anonymousLoginWithID(t, srv.URL, "k")

	resp, body := submitScore(t, srv.URL, "k", token, boardID, map[string]int64{"score": 400})

	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	assert.Equal(t, []int{1, 0}, []int{currentPeriod(t, c, boardID), currentPeriod(t, c, otherBoard)})
}

func currentPeriod(t *testing.T, c *cluster, boardID int64) int {
	t.Helper()
	var period int
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(), `SELECT current_period FROM leaderboards WHERE id = $1`, boardID).Scan(&period))
	return period
}

// The period ends while the change waits for the row of the board.
func TestLeaderboardUpdate_should_close_a_period_that_ends_while_it_waits(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 2, "k")
	boardID, _ := seedOverdueBoard(t, c, tenantID, projectID, "best")
	_, err := c.bootstrapPool.Exec(t.Context(), `UPDATE leaderboards SET next_reset_at = now() + interval '1 second' WHERE id = $1`, boardID)
	require.NoError(t, err)
	hold, err := c.bootstrapPool.Begin(t.Context())
	require.NoError(t, err)
	_, err = hold.Exec(t.Context(), `SELECT 1 FROM leaderboards WHERE id = $1 FOR UPDATE`, boardID)
	require.NoError(t, err)
	actor := seedActor(t, c)
	changed := make(chan error, 1)
	go func() {
		_, err := projectadmin.UpdateLeaderboard(t.Context(), db.NewPool(c.appPool), tenantID, projectID, boardID,
			projectadmin.LeaderboardSettings{Name: "cup", SortOrder: "desc", ScoreOperator: "best", ResetSchedule: "monthly"}, nil, actor)
		changed <- err
	}()
	time.Sleep(1500 * time.Millisecond) // The period ends now.
	require.NoError(t, hold.Rollback(t.Context()))
	require.NoError(t, <-changed)

	assert.Equal(t, 1, currentPeriod(t, c, boardID))
}

// ---- a client submission lowers a total above score_max ----

func totalAfterClientSubmit(t *testing.T, serverTotal int64) int64 {
	t.Helper()
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 2, "secret-k")
	seedAPIKey(t, c.bootstrapPool, tenantID, &projectID, "pub-k", "publishable")
	var boardID int64
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`INSERT INTO leaderboards (tenant_id, project_id, name, score_operator, client_submissions, score_min, score_max)
		 VALUES ($1, $2, 'xp', 'incr', true, 0, 1000) RETURNING id`, tenantID, projectID).Scan(&boardID))
	srv := newServerForCluster(t, c)
	token, playerID := anonymousLoginWithID(t, srv.URL, "pub-k")
	resp, body := authedReq(t, http.MethodPost, serverScoresURL(srv.URL, boardID), "secret-k", "",
		map[string]int64{"player_id": playerID, "score": serverTotal})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))

	resp, body = submitScore(t, srv.URL, "pub-k", token, boardID, map[string]int64{"score": 1})

	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	return scoresByPeriod(t, c, boardID)[0]
}

func TestClientSubmit_should_not_lower_a_total_that_the_game_server_gave(t *testing.T) {
	assert.GreaterOrEqual(t, totalAfterClientSubmit(t, 5000), int64(5000))
}

func TestClientSubmit_control_should_add_to_a_total_inside_the_bounds(t *testing.T) {
	assert.Equal(t, int64(501), totalAfterClientSubmit(t, 500))
}

// ---- PATCH /v1/profile locks two rows in two orders ----

func patchStatuses(t *testing.T, first, second map[string]string) []int {
	t.Helper()
	p := newSocialPair(t)
	setPlayerEmail(t, p.c, p.idA, "old@example.com")
	_, err := p.c.bootstrapPool.Exec(t.Context(), `UPDATE project_players SET password_hash = '\x01' WHERE id = $1`, p.idA)
	require.NoError(t, err)
	hold, err := p.c.bootstrapPool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(context.Background()) }()
	_, err = hold.Exec(t.Context(), `SELECT 1 FROM player_accounts WHERE id = $1 FOR UPDATE`, p.accA)
	require.NoError(t, err)
	statuses := make(chan int, 2)
	patch := func(body map[string]string) {
		resp, _ := authedReq(t, http.MethodPatch, p.url+"/v1/profile", "k", p.tokA, body)
		statuses <- resp.StatusCode
	}
	go patch(first)
	waitForBlockedSessions(t, p.c, 1)
	go patch(second)
	waitForBlockedSessions(t, p.c, 2)
	require.NoError(t, hold.Rollback(t.Context()))
	return []int{<-statuses, <-statuses}
}

func TestProfilePatch_should_not_deadlock_with_a_patch_of_the_email(t *testing.T) {
	statuses := patchStatuses(t,
		map[string]string{"display_name": "Nova", "xuid": "123"},
		map[string]string{"email": "new@example.com", "display_name": "Nova"})

	assert.ElementsMatch(t, []int{http.StatusNoContent, http.StatusAccepted}, statuses)
}

func TestProfilePatch_control_should_not_deadlock_with_the_same_lock_order(t *testing.T) {
	statuses := patchStatuses(t,
		map[string]string{"display_name": "Nova", "xuid": "123"},
		map[string]string{"display_name": "Nova", "xuid": "456"})

	assert.ElementsMatch(t, []int{http.StatusNoContent, http.StatusNoContent}, statuses)
}

// The tenant ban locks the account and then the players
// (playerToggleBanHandler). This test runs its two statements.
func TestProfilePatch_should_not_deadlock_with_a_tenant_ban(t *testing.T) {
	p := newSocialPair(t)
	setPlayerEmail(t, p.c, p.idA, "old@example.com")
	_, err := p.c.bootstrapPool.Exec(t.Context(), `UPDATE project_players SET password_hash = '\x01' WHERE id = $1`, p.idA)
	require.NoError(t, err)
	ban, err := p.c.bootstrapPool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = ban.Rollback(context.Background()) }()
	_, err = ban.Exec(t.Context(), `SELECT id FROM player_accounts WHERE id = $1 FOR NO KEY UPDATE`, p.accA)
	require.NoError(t, err)
	status := make(chan int, 1)
	go func() {
		resp, _ := authedReq(t, http.MethodPatch, p.url+"/v1/profile", "k", p.tokA,
			map[string]string{"email": "new@example.com", "display_name": "Nova"})
		status <- resp.StatusCode
	}()
	waitForBlockedSessions(t, p.c, 1)

	_, banErr := ban.Exec(t.Context(), `UPDATE project_players SET session_epoch = session_epoch + 1 WHERE player_account_id = $1`, p.accA)
	_ = ban.Commit(context.Background())

	assert.Equal(t, []any{nil, http.StatusAccepted}, []any{banErr, <-status})
}

// The player has the link to the account of linkMail and proves that address
// again. The verify locks the player and then the account. The ban locks the
// account and then the player.
func verifyDuringBan(t *testing.T, banTouchesPlayer bool) []any {
	t.Helper()
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "lk")
	srv, rec := newFullStackServer(t, c)
	ann := signupVerifiedPlayer(t, srv.URL, "lk", rec, linkMail, linkGamePW)
	_, err := c.bootstrapPool.Exec(t.Context(), `UPDATE project_players SET email = 'second@example.com' WHERE id = $1`, ann.PlayerID)
	require.NoError(t, err)
	resp, body := authedReq(t, http.MethodPatch, srv.URL+"/v1/profile", "lk", ann.AccessToken, map[string]string{"email": linkMail})
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	code := latestVerifyCode(t, rec)
	ban, err := c.bootstrapPool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = ban.Rollback(context.Background()) }()
	_, err = ban.Exec(t.Context(), `SELECT id FROM player_accounts WHERE email = $1 FOR UPDATE`, linkMail)
	require.NoError(t, err)
	status := make(chan int, 1)
	go func() {
		got, _ := verifyEmail(t, srv.URL, "lk", ann.AccessToken, linkMail, code, linkGamePW)
		status <- got
	}()
	waitForBlockedSessions(t, c, 1)
	var banErr error
	if banTouchesPlayer {
		_, banErr = ban.Exec(t.Context(), `UPDATE project_players SET session_epoch = session_epoch + 1 WHERE id = $1`, ann.PlayerID)
	}
	_ = ban.Rollback(context.Background())
	return []any{banErr, <-status}
}

func TestAuthVerify_should_not_deadlock_with_a_tenant_ban(t *testing.T) {
	assert.Equal(t, []any{nil, http.StatusOK}, verifyDuringBan(t, true))
}

func TestAuthVerify_control_should_end_when_the_account_lock_ends(t *testing.T) {
	assert.Equal(t, []any{nil, http.StatusOK}, verifyDuringBan(t, false))
}

// ---- invites from before the block ----

func joinPrivateSessionAfter(t *testing.T, block bool) int {
	t.Helper()
	p := newSocialPair(t)
	setPlayerEmail(t, p.c, p.idB, "b@example.com")
	p.setEdge(t, p.accA, p.accB, "accepted")
	resp, body := authedReq(t, http.MethodPost, p.url+"/v1/game-session", "k", p.tokA,
		map[string]any{"public_addr": addr("1.2.3.4", 9000), "max_players": 4, "private": true})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	var sess sessionResp
	require.NoError(t, json.Unmarshal(body, &sess))
	resp, body = authedReq(t, http.MethodPost, p.url+"/v1/invite", "k", p.tokA,
		map[string]any{"to_email": "b@example.com", "session_id": sess.SessionID})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	if block {
		require.Equal(t, http.StatusOK, p.friend(t, p.tokA, p.idB, "block"))
	}

	resp, _ = authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/game-session/%s/join", p.url, sess.SessionID), "k", p.tokB,
		map[string]any{"public_addr": addr("5.6.7.8", 9001)})

	return resp.StatusCode
}

func TestFriendBlock_should_end_an_open_invite_to_a_private_session(t *testing.T) {
	assert.NotEqual(t, http.StatusOK, joinPrivateSessionAfter(t, true))
}

func TestFriendBlock_control_should_keep_the_invite_of_a_friend(t *testing.T) {
	assert.Equal(t, http.StatusOK, joinPrivateSessionAfter(t, false))
}

func acceptPartyInviteAfter(t *testing.T, block bool) error {
	t.Helper()
	p := newSocialPair(t)
	p.setEdge(t, p.accA, p.accB, "accepted")
	store := party.NewStore(db.NewPool(p.c.appPool))
	ctx := db.WithTenant(t.Context(), p.tenantID)
	created, err := store.Create(ctx, p.projectID, p.idA, party.Settings{Mode: "match_only", MinCount: 2, MaxCount: 4, CountMultiple: 1})
	require.NoError(t, err)
	invite, err := store.InviteFriend(ctx, p.projectID, created.ID, p.idA, created.Version, p.idB)
	require.NoError(t, err)
	if block {
		require.Equal(t, http.StatusOK, p.friend(t, p.tokA, p.idB, "block"))
	}

	_, err = store.ResolveInvite(ctx, p.projectID, invite.ID, p.idB, invite.PartyVersion, true)

	return err
}

func TestFriendBlock_should_end_an_open_party_invite(t *testing.T) {
	assert.ErrorIs(t, acceptPartyInviteAfter(t, true), party.ErrInvite)
}

func TestFriendBlock_control_should_keep_the_party_invite_of_a_friend(t *testing.T) {
	assert.NoError(t, acceptPartyInviteAfter(t, false))
}

// ---- the network address of a disabled friend ----

func friendAddressStatus(t *testing.T, disabled bool) int {
	t.Helper()
	p := newSocialPair(t)
	p.setEdge(t, p.accA, p.accB, "accepted")
	resp, body := authedReq(t, http.MethodPut, p.url+"/v1/account/remote-addrs", "k", p.tokB,
		remoteAddrsBody{Addresses: []remoteAddrEntry{{Type: "ip", Address: "203.0.113.9:9000"}}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	if disabled {
		disablePlayerRow(t, p.c, p.idB)
	}

	resp, _ = authedReq(t, http.MethodGet, fmt.Sprintf("%s/v1/friends/%d/remote-addrs", p.url, p.idB), "k", p.tokA, nil)

	return resp.StatusCode
}

func TestFriendRemoteAddr_should_not_give_the_address_of_a_disabled_player(t *testing.T) {
	assert.NotEqual(t, http.StatusOK, friendAddressStatus(t, true))
}

func TestFriendRemoteAddr_control_should_give_the_address_of_a_friend(t *testing.T) {
	assert.Equal(t, http.StatusOK, friendAddressStatus(t, false))
}

// ---- indexes ----

func hasIndexThatStartsWith(t *testing.T, c *cluster, table, column string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, c.bootstrapPool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
		  WHERE i.indrelid = $1::regclass AND a.attname = $2)`, table, column).Scan(&ok))
	return ok
}

func TestIndexes_should_cover_the_social_paths(t *testing.T) {
	c := startCluster(t)
	cases := map[string]struct{ table, column string }{
		"purge_cascade_to_scores":         {"leaderboard_entries", "player_id"},
		"friend_request_by_display_name":  {"player_accounts", "display_name"},
		"control_friend_request_by_email": {"player_accounts", "email"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.True(t, hasIndexThatStartsWith(t, c, tc.table, tc.column))
		})
	}
}

// ---- a block and the other ways to meet the player ----

func TestFriendAccept_should_be_refused_beside_a_block(t *testing.T) {
	p := newSocialPair(t)
	p.setEdge(t, p.accB, p.accA, "pending")
	p.setEdge(t, p.accA, p.accB, "blocked")

	status := p.friend(t, p.tokA, p.idB, "accept")

	assert.Equal(t, []any{http.StatusConflict, "pending"}, []any{status, p.edge(t, p.accB, p.accA)})
}

// sessionWithBlock puts A and B in the session of a third player. It returns the
// address of the session.
func sessionWithBlock(t *testing.T, p *socialPair, blocker, blocked string) string {
	t.Helper()
	host, _ := anonymousLoginWithID(t, p.url, "k")
	session := p.url + "/v1/game-session/" + createSession(t, p.url, "k", host, 4).SessionID
	if blocker != "" {
		p.setEdge(t, blocker, blocked, "blocked")
	}
	for _, token := range []string{p.tokA, p.tokB} {
		resp, body := authedReq(t, http.MethodPost, session+"/join", "k", token, map[string]any{"public_addr": addr("5.6.7.8", 9001)})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}
	return session
}

func TestGameSession_should_not_show_a_member_to_the_other_side_of_a_block(t *testing.T) {
	for name, c := range map[string]struct {
		edge func(*socialPair) (string, string)
		want int
	}{
		"A blocked B":       {func(p *socialPair) (string, string) { return p.accA, p.accB }, 2},
		"B blocked A":       {func(p *socialPair) (string, string) { return p.accB, p.accA }, 2},
		"control: no block": {func(*socialPair) (string, string) { return "", "" }, 3},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSocialPair(t)
			blocker, blocked := c.edge(p)
			session := sessionWithBlock(t, p, blocker, blocked)

			var got []int
			for _, call := range []struct {
				method, path string
				body         any
			}{
				{http.MethodGet, "", nil},
				{http.MethodPost, "/heartbeat", map[string]any{}},
				{http.MethodPost, "/join", map[string]any{"public_addr": addr("5.6.7.8", 9001)}},
			} {
				resp, body := authedReq(t, call.method, session+call.path, "k", p.tokB, call.body)
				require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
				var out sessionResp
				require.NoError(t, json.Unmarshal(body, &out))
				got = append(got, len(out.Peers))
			}

			assert.Equal(t, []int{c.want, c.want, c.want}, got, "members that B sees: get, heartbeat, join")
		})
	}
}

func TestGameSessionSignals_should_not_pass_a_block(t *testing.T) {
	for name, c := range map[string]struct {
		block bool
		want  int
	}{"block": {true, http.StatusNotFound}, "control: no block": {false, http.StatusCreated}} {
		t.Run(name, func(t *testing.T) {
			p := newSocialPair(t)
			blocker := ""
			if c.block {
				blocker = p.accA
			}
			session := sessionWithBlock(t, p, blocker, p.accB)

			resp, _ := authedReq(t, http.MethodPost, session+"/signals", "k", p.tokB, map[string]any{
				"to_player_id": p.idA, "negotiation_id": "neg-1", "kind": "offer", "payload": "v=0"})

			assert.Equal(t, c.want, resp.StatusCode)
		})
	}
}

func TestGameSessionSignals_should_not_deliver_an_old_signal_after_a_block(t *testing.T) {
	p := newSocialPair(t)
	session := sessionWithBlock(t, p, "", "")
	resp, body := authedReq(t, http.MethodPost, session+"/signals", "k", p.tokB, map[string]any{
		"to_player_id": p.idA, "negotiation_id": "neg-1", "kind": "offer", "payload": "v=0"})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	poll := func() int {
		resp, body := authedReq(t, http.MethodGet, session+"/signals", "k", p.tokA, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var out signalPollResponse
		require.NoError(t, json.Unmarshal(body, &out))
		return len(out.Signals)
	}
	before := poll()
	p.setEdge(t, p.accB, p.accA, "blocked")

	assert.Equal(t, []int{1, 0}, []int{before, poll()})
}
