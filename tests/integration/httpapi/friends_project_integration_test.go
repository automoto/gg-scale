//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// friendPair is two players with linked accounts in one project.
type friendPair struct {
	c          *cluster
	url        string
	tenantID   int64
	tokA, tokB string
	idA, idB   int64
}

// newFriendPair also makes "tenant-wide", a key that is for all projects.
func newFriendPair(t *testing.T) friendPair {
	t.Helper()
	c := startCluster(t)
	p := friendPair{c: c}
	p.tenantID, _ = seedTenantWithAPIKey(t, c.bootstrapPool, 0, "pinned")
	seedAPIKey(t, c.bootstrapPool, p.tenantID, nil, "tenant-wide", "secret")
	p.url = newServerForCluster(t, c).URL
	p.tokA, p.idA = anonymousLoginWithID(t, p.url, "pinned")
	p.tokB, p.idB = anonymousLoginWithID(t, p.url, "pinned")
	return p
}

// moveB puts player B in another project of the tenant.
func (p friendPair) moveB(t *testing.T) {
	t.Helper()
	_, err := p.c.bootstrapPool.Exec(context.Background(),
		`WITH other AS (INSERT INTO projects (tenant_id, name) VALUES ($1, 'sibling') RETURNING id)
		 UPDATE project_players SET project_id = (SELECT id FROM other) WHERE id = $2`, p.tenantID, p.idB)
	require.NoError(t, err)
}

type listedFriend struct {
	AccountID string `json:"account_id"`
	PlayerID  *int64 `json:"player_id"`
}

func (p friendPair) list(t *testing.T, key, status string) []listedFriend {
	t.Helper()
	resp, body := authedReq(t, http.MethodGet, p.url+"/v1/friends?status="+status, key, p.tokA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out struct {
		Items []listedFriend `json:"items"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	return out.Items
}

func TestFriends_should_find_the_target_with_a_key_of_the_whole_tenant(t *testing.T) {
	for _, key := range []string{"pinned", "tenant-wide"} {
		t.Run(key, func(t *testing.T) {
			p := newFriendPair(t)
			linkPlayerAccount(t, p.c, p.idA)
			linkPlayerAccount(t, p.c, p.idB)

			resp, body := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/friends/%d/request", p.url, p.idB), key, p.tokA, nil)

			assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		})
	}
}

func TestFriends_should_not_find_a_player_of_another_project_with_a_key_of_the_whole_tenant(t *testing.T) {
	p := newFriendPair(t)
	linkPlayerAccount(t, p.c, p.idA)
	linkPlayerAccount(t, p.c, p.idB)
	p.moveB(t)

	resp, body := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/friends/%d/request", p.url, p.idB), "tenant-wide", p.tokA, nil)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(body))
}

func TestFriends_should_list_the_player_id_with_a_key_of_the_whole_tenant(t *testing.T) {
	p := newFriendPair(t)
	makeFriends(t, p.c, p.url, "pinned", p.idA, p.tokA, p.idB, p.tokB)

	got := p.list(t, "tenant-wide", "accepted")

	require.Len(t, got, 1)
	assert.Equal(t, &p.idB, got[0].PlayerID)
}

func TestFriends_should_remove_a_listed_friend_of_another_project_by_account(t *testing.T) {
	p := newFriendPair(t)
	makeFriends(t, p.c, p.url, "pinned", p.idA, p.tokA, p.idB, p.tokB)
	p.moveB(t)
	listed := p.list(t, "pinned", "accepted")
	require.Len(t, listed, 1)
	require.Nil(t, listed[0].PlayerID)

	resp, body := authedReq(t, http.MethodDelete, p.url+"/v1/friends/accounts/"+listed[0].AccountID, "pinned", p.tokA, nil)

	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(body))
	assert.Empty(t, p.list(t, "pinned", "accepted"))
}

func TestFriends_should_unblock_a_listed_player_of_another_project_by_account(t *testing.T) {
	p := newFriendPair(t)
	linkPlayerAccount(t, p.c, p.idA)
	linkPlayerAccount(t, p.c, p.idB)
	resp, body := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/friends/%d/block", p.url, p.idB), "pinned", p.tokA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	p.moveB(t)
	listed := p.list(t, "pinned", "blocked")
	require.Len(t, listed, 1)

	resp, body = authedReq(t, http.MethodPost, p.url+"/v1/friends/accounts/"+listed[0].AccountID+"/unblock", "pinned", p.tokA, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Empty(t, p.list(t, "pinned", "blocked"))
}

// The blocked player must not end the block, and must not see that it exists.
func TestFriends_should_not_let_the_blocked_player_end_a_block_by_account(t *testing.T) {
	p := newFriendPair(t)
	linkPlayerAccount(t, p.c, p.idA)
	linkPlayerAccount(t, p.c, p.idB)
	resp, body := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/friends/%d/block", p.url, p.idB), "pinned", p.tokA, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var accountA string
	require.NoError(t, p.c.bootstrapPool.QueryRow(context.Background(),
		`SELECT player_account_id::text FROM project_players WHERE id = $1`, p.idA).Scan(&accountA))

	remove, _ := authedReq(t, http.MethodDelete, p.url+"/v1/friends/accounts/"+accountA, "pinned", p.tokB, nil)
	unblock, _ := authedReq(t, http.MethodPost, p.url+"/v1/friends/accounts/"+accountA+"/unblock", "pinned", p.tokB, nil)

	assert.Equal(t, []int{http.StatusNotFound, http.StatusNotFound}, []int{remove.StatusCode, unblock.StatusCode})
	assert.Len(t, p.list(t, "pinned", "blocked"), 1)
}

// A person can play another game of the platform, so a request in the list can
// be from somebody with no player in this project.
func TestFriends_should_answer_a_listed_person_of_another_project_by_account(t *testing.T) {
	for _, tc := range []struct{ action, status string }{{"accept", "accepted"}, {"reject", "rejected"}, {"block", "blocked"}} {
		t.Run(tc.action, func(t *testing.T) {
			p := newFriendPair(t)
			linkPlayerAccount(t, p.c, p.idA)
			linkPlayerAccount(t, p.c, p.idB)
			resp, body := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/friends/%d/request", p.url, p.idA), "pinned", p.tokB, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			p.moveB(t)
			listed := p.list(t, "pinned", "pending")
			require.Len(t, listed, 1)

			resp, body = authedReq(t, http.MethodPost, p.url+"/v1/friends/accounts/"+listed[0].AccountID+"/"+tc.action, "pinned", p.tokA, nil)

			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var statuses []string
			require.NoError(t, p.c.bootstrapPool.QueryRow(t.Context(), `SELECT array_agg(status) FROM friend_edges`).Scan(&statuses))
			assert.Equal(t, []string{tc.status}, statuses)
		})
	}
}

// The answer is the same with a block of the other person, with no relation and
// with an unknown account, so it tells nothing.
func TestFriends_should_not_tell_about_an_account_that_is_not_in_the_list(t *testing.T) {
	p := newFriendPair(t)
	linkPlayerAccount(t, p.c, p.idA)
	accountB := linkPlayerAccountReturningID(t, p.c, p.idB)
	post := func(account string) (got []int) {
		for _, action := range []string{"accept", "reject", "block"} {
			resp, _ := authedReq(t, http.MethodPost, p.url+"/v1/friends/accounts/"+account+"/"+action, "pinned", p.tokA, nil)
			got = append(got, resp.StatusCode)
		}
		return got
	}

	stranger := post(accountB)
	resp, body := authedReq(t, http.MethodPost, fmt.Sprintf("%s/v1/friends/%d/block", p.url, p.idA), "pinned", p.tokB, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	blockedMe := post(accountB)
	unknown := post("6f9619ff-8b86-4d01-b42d-00cf4fc964ff")
	malformed := post("not-an-id")

	want := []int{http.StatusNotFound, http.StatusNotFound, http.StatusNotFound}
	assert.Equal(t, [][]int{want, want, want, want}, [][]int{stranger, blockedMe, unknown, malformed})
}
