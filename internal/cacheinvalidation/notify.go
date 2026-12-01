package cacheinvalidation

import (
	"context"
	"encoding/json"
	"fmt"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// Event kinds carried in a notification payload.
const (
	kindAPIKey       = "api_key"
	kindOverride     = "override"
	kindSessionEpoch = "session_epoch"
)

// The Notify helpers queue an invalidation that every host's Listener applies.
// Call them with the transaction that makes the write: Postgres delivers the
// notification only on commit, so a rolled-back write sends nothing. Call them
// only for writes that change cached data.

// NotifyAPIKeys drops a tenant's cached API keys on every host. Use it after a
// change to what an API key lookup returns: a key revoke or scope change, a
// tenant disable or enable, a tier change, or a connection limit change.
func NotifyAPIKeys(ctx context.Context, tx sqlcgen.DBTX, tenantID int64) error {
	return notify(ctx, tx, event{Kind: kindAPIKey, TenantID: tenantID})
}

// NotifyOverrides drops a tenant's cached rate limit overrides on every host.
func NotifyOverrides(ctx context.Context, tx sqlcgen.DBTX, tenantID int64) error {
	return notify(ctx, tx, event{Kind: kindOverride, TenantID: tenantID})
}

// NotifySessionEpochs drops the cached session epochs of players whose
// session_epoch changed or whose row was deleted. No ids sends nothing.
func NotifySessionEpochs(ctx context.Context, tx sqlcgen.DBTX, playerIDs ...int64) error {
	events := make([]event, len(playerIDs))
	for i, id := range playerIDs {
		events[i] = event{Kind: kindSessionEpoch, PlayerID: id}
	}
	return notify(ctx, tx, events...)
}

func notify(ctx context.Context, tx sqlcgen.DBTX, events ...event) error {
	if len(events) == 0 {
		return nil
	}
	payloads := make([]string, len(events))
	for i, e := range events {
		b, err := json.Marshal(e)
		if err != nil {
			return fmt.Errorf("cache invalidation payload: %w", err)
		}
		payloads[i] = string(b)
	}
	err := sqlcgen.New(tx).NotifyCacheInvalidation(ctx, sqlcgen.NotifyCacheInvalidationParams{Channel: Channel, Payloads: payloads})
	if err != nil {
		return fmt.Errorf("cache invalidation notify: %w", err)
	}
	return nil
}
