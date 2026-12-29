//go:build integration

package managementapi_test

// A management token that ends while a request is open, and two changes of the
// features of one API key at the same time.

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/projectadmin"
)

// slowCreate sends the headers of a key create, waits until the server let the
// token in, runs change, and then sends the body. It returns the answer and the
// number of keys.
func (f *fixture) slowCreate(change string) (status, keys int) {
	f.t.Helper()
	value, id := f.token(f.tenantA, f.projectA, f.ownerID, []string{"keys:create"}, time.Hour)
	body, send := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, f.srv.URL+"/v1/project/api-keys", body)
	require.NoError(f.t, err)
	req.Header.Set("Authorization", "Bearer "+value)
	req.Header.Set("Content-Type", "application/json")
	answer := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			answer <- 0
			return
		}
		_ = resp.Body.Close()
		answer <- resp.StatusCode
	}()
	require.Eventually(f.t, func() bool {
		return f.count(`SELECT count(*) FROM management_tokens WHERE id = $1 AND last_used_at IS NOT NULL`, id) == 1
	}, 8*time.Second, 10*time.Millisecond, "the server did not let the token in")
	f.exec(change, id)
	_, err = io.WriteString(send, `{"label":"late"}`)
	require.NoError(f.t, err)
	require.NoError(f.t, send.Close())
	return <-answer, f.count(`SELECT count(*) FROM api_keys WHERE project_id = $1`, f.projectA)
}

func TestManagementToken_should_make_no_key_when_the_token_ends_while_the_body_arrives(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		status int
		keys   int
	}{
		"revoked": {`UPDATE management_tokens SET revoked_at = now() WHERE id = $1`, http.StatusUnauthorized, 0},
		"expired": {`UPDATE management_tokens SET expires_at = now() WHERE id = $1`, http.StatusUnauthorized, 0},
		"creator disabled": {`UPDATE control_panel_users SET disabled_at = now()
			WHERE id = (SELECT created_by_user_id FROM management_tokens WHERE id = $1)`, http.StatusUnauthorized, 0},
		"tenant disabled": {`UPDATE tenants SET disabled_at = now(), disabled_by = 'platform'
			WHERE id = (SELECT tenant_id FROM management_tokens WHERE id = $1)`, http.StatusUnauthorized, 0},
		"no change": {`SELECT $1::bigint`, http.StatusOK, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)

			status, keys := f.slowCreate(tc.change)

			assert.Equal(t, []int{tc.status, tc.keys}, []int{status, keys})
		})
	}
}

func TestUpdateAPIKeyFeatures_should_not_bring_back_a_feature_that_another_change_removes(t *testing.T) {
	f := newFixture(t)
	id := f.key(f.tenantA, f.projectA, "secret", "server", "matchmaker", "fleet")
	ctx := context.Background()
	other, err := f.owner.Begin(ctx)
	require.NoError(t, err)
	_, err = other.Exec(ctx, `UPDATE api_keys SET scopes = '{matchmaker}' WHERE id = $1`, id)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		// The person saw the key with the fleet feature and takes the
		// matchmaker away.
		done <- projectadmin.UpdateAPIKeyFeatures(ctx, f.pool, f.authz, nil, projectadmin.KeySwitches{FleetEnabled: true}, f.tenantA,
			projectadmin.KeyScope{TenantWide: true}, id, []string{"fleet"}, projectadmin.Actor{UserID: f.ownerID})
	}()
	require.Eventually(t, func() bool {
		return f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 1
	}, 8*time.Second, 10*time.Millisecond, "the change does not wait for the key")

	require.NoError(t, other.Commit(ctx))

	require.ErrorIs(t, <-done, projectadmin.ErrScopeNotGrantable)
	assert.Zero(t, f.count(`SELECT count(*) FROM api_keys WHERE id = $1 AND 'fleet' = ANY(scopes)`, id))
}
