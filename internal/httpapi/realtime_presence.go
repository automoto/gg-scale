package httpapi

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// presenceLiveness keeps the presence rows of connected players online, and
// lets the row of a player end after its last connection closed. The sweep of
// the live connections calls keepOnline.
type presenceLiveness struct {
	deps Deps
	// lease is how long a row stays online with no sweep, for example after a
	// crash of this server.
	lease time.Duration
	// offlineAfter is the time that a player has to connect again.
	offlineAfter time.Duration
	// ends limits the writes of a mass disconnect.
	ends chan struct{}
}

const (
	defaultPresenceOfflineAfter = 90 * time.Second
	minPresenceLease            = 5 * time.Minute
	presenceEndWriters          = 4
	presenceWriteTimeout        = 5 * time.Second
)

func newPresenceLiveness(d Deps, heartbeat time.Duration) *presenceLiveness {
	offlineAfter := d.PresenceOfflineAfter
	if offlineAfter <= 0 {
		offlineAfter = defaultPresenceOfflineAfter
	}
	return &presenceLiveness{
		deps:         d,
		lease:        max(minPresenceLease, 10*heartbeat),
		offlineAfter: offlineAfter,
		ends:         make(chan struct{}, presenceEndWriters),
	}
}

// keepPresenceSQL takes the connections of one tenant, one for each player. It
// writes a row when the connection is new to it, or when half of its time is
// gone.
const keepPresenceSQL = `UPDATE presence p
	SET connection_id = c.connection_id, online_until = now() + make_interval(secs => $4::float8)
	FROM unnest($2::bigint[], $3::text[]) AS c(player_id, connection_id)
	WHERE p.tenant_id = $1 AND p.player_id = c.player_id
	  AND (p.connection_id IS DISTINCT FROM c.connection_id
	       OR p.online_until IS NULL
	       OR p.online_until < now() + make_interval(secs => $4::float8 / 2))`

// keepOnline writes the live connections of many tenants in one round trip. It
// is not part of the transaction of the check, so a failure here closes no
// connection.
func (p *presenceLiveness) keepOnline(byTenant map[int64][]*wsConnState) {
	batch := &pgx.Batch{}
	for tenantID, conns := range byTenant {
		// Always the same connection of a player, so that two connections do
		// not write the row at each sweep.
		byPlayer := make(map[int64]string, len(conns))
		for _, st := range conns {
			byPlayer[st.playerID] = max(byPlayer[st.playerID], st.id)
		}
		players := slices.Sorted(maps.Keys(byPlayer))
		ids := make([]string, 0, len(players))
		for _, player := range players {
			ids = append(ids, byPlayer[player])
		}
		batch.Queue(`SELECT set_config('app.tenant_id', $1, true)`, strconv.FormatInt(tenantID, 10))
		batch.Queue(keepPresenceSQL, tenantID, players, ids, p.lease.Seconds())
	}
	if batch.Len() == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), presenceWriteTimeout)
	defer cancel()
	if err := p.deps.Pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return tx.SendBatch(ctx, batch).Close()
	}); err != nil {
		slog.Warn("realtime: presence of connected players not kept", "err", err, "tenants", len(byTenant))
	}
	// A connection that closed since the check began: the write above can come
	// after the write of its end, so the end is written again.
	for _, conns := range byTenant {
		for _, st := range conns {
			if st.isClosed() {
				go p.end(st)
			}
		}
	}
}

// end starts the time after which the player reads as offline, and then tells
// the friends. The row ends without the message when this server stops first.
func (p *presenceLiveness) end(st *wsConnState) {
	st.markClosed()
	ctx, cancel := context.WithTimeout(db.WithTenant(context.Background(), st.tenantID), presenceWriteTimeout)
	defer cancel()
	select {
	case p.ends <- struct{}{}:
	case <-ctx.Done():
		return // the lease ends the row
	}
	err := p.deps.Pool.Q(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).EndPresence(ctx, sqlcgen.EndPresenceParams{
			PlayerID: st.playerID, ConnectionID: st.id, OfflineAfterSeconds: p.offlineAfter.Seconds(),
		})
	})
	<-p.ends
	if err != nil {
		slog.WarnContext(ctx, "realtime: presence of a closed connection not ended", "err", err, "tenant_id", st.tenantID, "player_id", st.playerID)
		return
	}
	time.AfterFunc(p.offlineAfter, func() { p.tellFriends(st) })
}

func (p *presenceLiveness) tellFriends(st *wsConnState) {
	ctx, cancel := context.WithTimeout(db.WithTenant(context.Background(), st.tenantID), presenceWriteTimeout)
	defer cancel()
	var offline bool
	err := p.deps.Pool.Q(ctx, func(tx pgx.Tx) error {
		var err error
		offline, err = sqlcgen.New(tx).PresenceWentOffline(ctx, sqlcgen.PresenceWentOfflineParams{
			PlayerID: st.playerID, ConnectionID: st.id,
		})
		return err
	})
	if err != nil {
		slog.WarnContext(ctx, "realtime: presence not read for the offline message", "err", err, "tenant_id", st.tenantID, "player_id", st.playerID)
		return
	}
	if offline {
		pushPresence(ctx, p.deps, st.playerID, st.projectID, "offline", nil)
	}
}
