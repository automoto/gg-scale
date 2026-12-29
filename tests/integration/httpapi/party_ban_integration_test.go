//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/party"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/tenant"
)

// The ban is only in the database: the message that ends the session of the
// player did not reach this server yet.
func TestPartyWrites_should_refuse_a_player_whose_ban_this_server_did_not_hear_of(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "party-ban")
	_, err := c.bootstrapPool.Exec(t.Context(), `UPDATE api_keys SET scopes = '{matchmaker}' WHERE tenant_id = $1`, tenantID)
	require.NoError(t, err)
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	pool := db.NewPool(c.appPool)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	srv := httptest.NewServer(httpapi.NewRouter(httpapi.Deps{
		Pool: pool, Lookup: tenant.NewSQLLookup(c.appPool), Limiter: ratelimit.NewCacheLimiter(c.cache), Signer: signer, Cache: c.cache,
		RBAC: authorizer, Matchmaker: matchmaker.NewPGQueue(pool), PartyEnqueueEnabled: true, MatchmakerTicketTTL: time.Minute,
	}))
	t.Cleanup(srv.Close)
	token, playerID := anonymousLoginWithID(t, srv.URL, "party-ban")
	account := linkPlayerAccountReturningID(t, c, playerID)
	settings := map[string]any{"mode": "match_only", "min_count": 1, "max_count": 1, "count_multiple": 1}
	var p party.Party
	require.Equal(t, http.StatusOK, partyCall(t, srv.URL, token, http.MethodPost, "/v1/parties", map[string]any{"settings": settings}, &p))
	path := fmt.Sprintf("/v1/parties/%d", p.ID)
	_, err = c.bootstrapPool.Exec(t.Context(),
		`INSERT INTO tenant_player_bans (tenant_id, player_account_id, reason) VALUES ($1, $2, 'cheats')`, tenantID, account)
	require.NoError(t, err)
	version := map[string]any{"expected_version": p.Version}

	got := map[string]int{
		"create":           partyCall(t, srv.URL, token, http.MethodPost, "/v1/parties", map[string]any{"settings": settings}, nil),
		"join":             partyCall(t, srv.URL, token, http.MethodPost, "/v1/parties/join", map[string]any{"code": "0123456789abcdef"}, nil),
		"ready":            partyCall(t, srv.URL, token, http.MethodPut, path+"/members/me/ready", map[string]any{"expected_version": p.Version, "ready": true, "properties": map[string]any{}}, nil),
		"queue":            partyCall(t, srv.URL, token, http.MethodPost, path+"/queue", version, nil),
		"cancel the queue": partyCall(t, srv.URL, token, http.MethodDelete, path+"/queue", version, nil),
		"kick":             partyCall(t, srv.URL, token, http.MethodDelete, path+"/members/1", version, nil),
		"decline":          partyCall(t, srv.URL, token, http.MethodDelete, "/v1/party-invites/1", version, nil),
		"revoke a code":    partyCall(t, srv.URL, token, http.MethodDelete, path+"/invite-codes/1", version, nil),
		"disband":          partyCall(t, srv.URL, token, http.MethodDelete, path, version, nil),
		"leave":            partyCall(t, srv.URL, token, http.MethodDelete, path+"/members/me", version, nil),
	}

	assert.Equal(t, map[string]int{"create": 403, "join": 403, "ready": 403, "queue": 403, "cancel the queue": 403,
		"kick": 403, "decline": 403, "revoke a code": 403, "disband": 403, "leave": 200}, got)
}

// partyCall sends one party request and returns its status. A nil out ignores
// the body.
func partyCall(t *testing.T, base, token, method, path string, body, out any) int {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(method, base+path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer party-ban")
	req.Header.Set("X-Session-Token", token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "key-1")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	if out != nil {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
	}
	return resp.StatusCode
}
