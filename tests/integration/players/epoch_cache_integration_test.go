//go:build integration

package players_test

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/playerauth"
)

type countingEpochs struct{ calls atomic.Int64 }

func (c *countingEpochs) CurrentEpoch(context.Context, int64) (int64, error) {
	c.calls.Add(1)
	return 1, nil
}

func TestAccountPortal_should_drop_the_local_epoch_cache_entry(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{"unlink", "unlink"},
		{"delete", "delete"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inner := &countingEpochs{}
			cache := playerauth.NewCachedEpochValidator(inner, time.Minute, nil)
			cache.SetHealthy(true)
			s := startSSOSiteWithEpochCache(t, cache)
			const email = "epoch@example.com"
			createVerifiedAccount(t, s.raw, email)
			c, csrf := s.passwordSession(t, email)
			ctx := context.Background()
			var tenantID, projectID, playerID int64
			require.NoError(t, s.raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('epoch') RETURNING id`).Scan(&tenantID))
			require.NoError(t, s.raw.QueryRow(ctx,
				`INSERT INTO projects (tenant_id, name) VALUES ($1, 'epoch') RETURNING id`, tenantID).Scan(&projectID))
			require.NoError(t, s.raw.QueryRow(ctx,
				`INSERT INTO project_players (tenant_id, project_id, external_id, player_account_id)
				 VALUES ($1, $2, 'epoch', (SELECT id FROM player_accounts WHERE email = $3)) RETURNING id`,
				tenantID, projectID, email).Scan(&playerID))
			_, err := cache.CurrentEpoch(ctx, playerID)
			require.NoError(t, err)

			resp, body := tfPostForm(t, c,
				s.url+accountBasePath+"/projects/"+strconv.FormatInt(playerID, 10)+"/"+tc.path,
				url.Values{"_csrf": {csrf}})
			require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
			_, err = cache.CurrentEpoch(ctx, playerID)

			require.NoError(t, err)
			assert.EqualValues(t, 2, inner.calls.Load())
		})
	}
}
