//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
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

func TestPlayerEpochBump_should_drop_the_local_epoch_cache_entry(t *testing.T) {
	tests := []struct {
		name   string
		action string
		form   url.Values
	}{
		{"disable", "disable", url.Values{"enable": {"false"}}},
		{"request delete", "request-delete", url.Values{}},
		{"tenant ban", "ban", url.Values{"ban": {"true"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newTokenPanel(t, false)
			inner := &countingEpochs{}
			cache := playerauth.NewCachedEpochValidator(inner, time.Minute, nil)
			cache.SetHealthy(true)
			owner := addTeamOwner(t, p, "epoch-owner@example.com")
			srv := panelServerWithEpochCache(t, p, cache)
			ctx := context.Background()
			var accountID string
			require.NoError(t, p.raw.QueryRow(ctx,
				`INSERT INTO player_accounts (email, password_hash, email_verified_at)
				 VALUES ('epoch-player@example.com', 'x', now()) RETURNING id`).Scan(&accountID))
			var playerID int64
			require.NoError(t, p.raw.QueryRow(ctx,
				`INSERT INTO project_players (tenant_id, project_id, external_id, player_account_id)
				 VALUES ($1, $2, 'epoch-player', $3) RETURNING id`,
				p.tenantID, p.project, accountID).Scan(&playerID))
			_, err := cache.CurrentEpoch(ctx, playerID)
			require.NoError(t, err)
			tc.form.Set("_csrf", owner.csrf)
			target := fmt.Sprintf("%s%s/tenants/%d/projects/%d/players/%d/%s",
				srv.URL, pathControlPanel, p.tenantID, p.project, playerID, tc.action)

			resp, err := owner.client.PostForm(target, tc.form)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Less(t, resp.StatusCode, http.StatusBadRequest)
			_, err = cache.CurrentEpoch(ctx, playerID)

			require.NoError(t, err)
			assert.EqualValues(t, 2, inner.calls.Load())
		})
	}
}
