package httpapi

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/playerauth"
)

// epochValidator adapts the app pool to playerauth.EpochValidator so the
// player middleware can reject a token whose session_epoch is stale (the player
// was banned, disabled, or changed their password after it was minted). Runs in
// a tenant Pool.Q, so project_players RLS scopes the lookup to the caller's
// tenant; a missing row (deleted / cross-tenant player) maps to ErrRevoked.
type epochValidator struct{ pool *db.Pool }

func (e epochValidator) CurrentEpoch(ctx context.Context, playerID int64) (int64, error) {
	var epoch int32
	err := e.pool.Q(ctx, func(tx pgx.Tx) error {
		v, qerr := sqlcgen.New(tx).GetPlayerSessionEpoch(ctx, playerID)
		epoch = v
		return qerr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, playerauth.ErrRevoked
	}
	if err != nil {
		return 0, err
	}
	return int64(epoch), nil
}

func sessionEpochValidator(d Deps) playerauth.EpochValidator {
	if d.SessionEpochValidator != nil {
		return d.SessionEpochValidator
	}
	return epochValidator{d.Pool}
}

// NewSessionEpochCache builds the shared HTTP/WebSocket epoch validator. The
// server-side verify route continues to query Postgres directly.
func NewSessionEpochCache(pool *db.Pool, ttl time.Duration, reg prometheus.Registerer) *playerauth.CachedEpochValidator {
	return playerauth.NewCachedEpochValidator(epochValidator{pool}, ttl, reg)
}

// dropCachedEpochs removes players from this process's epoch cache after a
// committed epoch bump, so this host does not wait for its own notification.
func dropCachedEpochs(d Deps, playerIDs ...int64) {
	c, _ := d.SessionEpochValidator.(*playerauth.CachedEpochValidator)
	for _, id := range playerIDs {
		c.Invalidate(id)
	}
}

// playerTenantBanned reports whether a ban of the tenant applies to the
// player: a ban of its linked account, or of the player account of its proven
// address (IsPlayerBannedByTenant). Runs in a tenant Pool.Q (project_players
// RLS-filtered). An anonymous player with no proven address can't be
// tenant-banned, so it returns false.
func playerTenantBanned(ctx context.Context, d Deps, playerID int64) (bool, error) {
	var banned bool
	err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
		_, e := sqlcgen.New(tx).IsPlayerBannedByTenant(ctx, playerID)
		if e == nil {
			banned = true
			return nil
		}
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		return e
	})
	return banned, err
}
