//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statDelta returns how much the number that query reads grows while do runs.
// Postgres writes the statistics of a connection when it closes.
func statDelta(t *testing.T, c *cluster, query string, do func()) int64 {
	t.Helper()
	read := func() int64 {
		c.appPool.Reset()
		c.bootstrapPool.Reset()
		time.Sleep(1500 * time.Millisecond)
		var n int64
		require.NoError(t, c.bootstrapPool.QueryRow(context.Background(), query).Scan(&n))
		return n
	}
	before := read()
	do()
	return read() - before
}

func TestStorageList_should_not_read_the_values_after_the_page(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "list")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access, playerID := anonymousLoginWithID(t, srv.URL, "list")
	// An automatic vacuum reads the values too.
	_, err := c.bootstrapPool.Exec(context.Background(),
		`ALTER TABLE storage_objects SET (autovacuum_enabled = false, toast.autovacuum_enabled = false)`)
	require.NoError(t, err)
	_, err = c.bootstrapPool.Exec(context.Background(), `
INSERT INTO storage_objects (tenant_id, project_id, owner_user_id, key, value)
SELECT $1, $2, $3, 'k' || k, to_jsonb((SELECT string_agg(md5(n::text || k::text), '') FROM generate_series(1, 12500) n))
FROM generate_series(1, 20) k`, tenantID, projectID, playerID)
	require.NoError(t, err)

	blocks := statDelta(t, c, `
SELECT coalesce(toast_blks_hit, 0) + coalesce(toast_blks_read, 0)
FROM pg_statio_user_tables WHERE relname = 'storage_objects'`, func() {
		got := storageRequestStatus(http.MethodGet, srv.URL+"/v1/storage/objects?limit=1", "list", access, nil, "")
		require.Equal(t, http.StatusOK, got.status, got.body)
	})

	assert.Less(t, blocks, int64(200))
}

type boardPage struct {
	Entries []struct {
		PlayerID int64 `json:"player_id"`
		Score    int64 `json:"score"`
		Rank     int64 `json:"rank"`
	} `json:"entries"`
	SelfRank int64 `json:"self_rank"`
}

// seedScores makes a board where player i of n has the score i / 2, so each
// score occurs twice. It returns the board and the first player id.
func seedScores(t *testing.T, c *cluster, tenantID, projectID int64, order string, n int) (board, first int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, c.bootstrapPool.QueryRow(ctx, `
INSERT INTO leaderboards (tenant_id, project_id, name, sort_order) VALUES ($1, $2, $3, $3) RETURNING id`,
		tenantID, projectID, order).Scan(&board))
	require.NoError(t, c.bootstrapPool.QueryRow(ctx, `
WITH p AS (
    INSERT INTO project_players (tenant_id, project_id, external_id, identity_kind)
    SELECT $1, $2, $3 || n, 'custom' FROM generate_series(1, $4::int) n RETURNING id
), e AS (
    INSERT INTO leaderboard_entries (tenant_id, leaderboard_id, player_id, score)
    SELECT $1, $5, id, row_number() OVER (ORDER BY id) / 2 FROM p
)
SELECT min(id) FROM p`, tenantID, projectID, order, n, board).Scan(&first))
	_, err := c.bootstrapPool.Exec(ctx, `ANALYZE leaderboard_entries`)
	require.NoError(t, err)
	return board, first
}

func getBoardPage(t *testing.T, url, key, token string) boardPage {
	t.Helper()
	resp, body := authedReq(t, http.MethodGet, url, key, token, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var page boardPage
	require.NoError(t, json.Unmarshal(body, &page))
	return page
}

func TestLeaderboardTop_should_not_read_the_whole_board(t *testing.T) {
	for _, order := range []string{"asc", "desc"} {
		t.Run(order, func(t *testing.T) {
			c := startCluster(t)
			tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 2, "k")
			srv := newServerForCluster(t, c)
			token, _ := anonymousLoginWithID(t, srv.URL, "k")
			board, _ := seedScores(t, c, tenantID, projectID, order, 5000)
			url := fmt.Sprintf("%s/v1/leaderboards/%d/top?limit=20", srv.URL, board)

			rows := statDelta(t, c, `
SELECT seq_tup_read + idx_tup_fetch FROM pg_stat_user_tables WHERE relname = 'leaderboard_entries'`, func() {
				getBoardPage(t, url, "k", token)
			})

			assert.Less(t, rows, int64(500))
		})
	}
}

func TestLeaderboardAroundMe_should_rank_equal_scores_by_player(t *testing.T) {
	c := startCluster(t)
	tenantID, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 2, "k")
	srv := newServerForCluster(t, c)
	token, self := anonymousLoginWithID(t, srv.URL, "k")
	// The scores of the 9 seeded players are 0 1 1 2 2 3 3 4 4. The caller has
	// 2 and the lowest player id.
	type row struct{ offset, score, rank int64 }
	for order, want := range map[string][]row{
		"asc":  {{1, 1, 1}, {2, 1, 2}, {-1, 2, 3}, {3, 2, 4}, {4, 2, 5}},
		"desc": {{5, 3, 2}, {6, 3, 3}, {-1, 2, 4}, {3, 2, 5}, {4, 2, 6}},
	} {
		t.Run(order, func(t *testing.T) {
			board, first := seedScores(t, c, tenantID, projectID, order, 9)
			_, err := c.bootstrapPool.Exec(context.Background(), `
INSERT INTO leaderboard_entries (tenant_id, leaderboard_id, player_id, score) VALUES ($1, $2, $3, 2)`, tenantID, board, self)
			require.NoError(t, err)

			page := getBoardPage(t, fmt.Sprintf("%s/v1/leaderboards/%d/around-me?radius=2", srv.URL, board), "k", token)

			got := make([]row, 0, len(page.Entries))
			for _, e := range page.Entries {
				offset := e.PlayerID - first
				if e.PlayerID == self {
					offset = -1
				}
				got = append(got, row{offset, e.Score, e.Rank})
			}
			assert.Equal(t, want, got)
			assert.Equal(t, want[2].rank, page.SelfRank)
		})
	}
}

// A device that still has the version of a deleted save must not overwrite the
// save that another device made after it.
func TestStorage_a_version_from_before_a_delete_should_not_match_the_new_save(t *testing.T) {
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "k")
	srv := newQuotaServerWithAllowAllLimiter(t, c)
	access := anonymousLogin(t, srv.URL, "k")
	target := srv.URL + "/v1/storage/objects/slot"
	put := func(body, ifMatch string) (int, string) {
		got := storageRequestStatus(http.MethodPut, target, "k", access, []byte(body), ifMatch)
		require.NoError(t, got.err)
		var out struct {
			Version json.Number `json:"version"`
		}
		_ = json.Unmarshal([]byte(got.body), &out)
		return got.status, out.Version.String()
	}
	_, stale := put(`{"by":"old"}`, "")
	require.Equal(t, http.StatusNoContent, storageRequestStatus(http.MethodDelete, target, "k", access, nil, "").status)
	_, fresh := put(`{"by":"new"}`, "")

	staleStatus, _ := put(`{"by":"stale"}`, stale)
	freshStatus, _ := put(`{"by":"next"}`, fresh)

	assert.Equal(t, []int{http.StatusPreconditionFailed, http.StatusOK}, []int{staleStatus, freshStatus})
}
