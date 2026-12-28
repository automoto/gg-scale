package realtime

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/automoto/gg-scale/internal/cache"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/tenant"
)

// Options configures ServeWS. Hub is required; everything else is optional.
type Options struct {
	Hub *Hub

	// Cache backs the per-player connection cap. Unused when MaxPerPlayer is 0.
	Cache cache.Store

	// TenantCap enforces the per-tenant CCU cap using the tier-aware burst
	// model (ConnectionCapForClass). nil disables the per-tenant cap. The
	// tenant's class is read from the request's API key; the limit is the
	// class envelope unless EnvMaxPerTenant overrides it.
	TenantCap ratelimit.ConnectionCap

	// EnvMaxPerTenant, when > 0, overrides the tier-derived per-tenant cap
	// with a fixed hard limit (no burst) — an operator escape hatch for
	// self-host. 0 means use the tenant's class envelope.
	EnvMaxPerTenant int64

	// MaxPerPlayer caps simultaneous connections from a single player
	// (one player). Stops a single player from opening N sockets and
	// burning the entire per-tenant budget. 0 disables the per-user cap.
	MaxPerPlayer int64

	// HeartbeatInterval controls server-initiated WebSocket pings. Zero
	// uses 30s in production; tests pass a large value to disable.
	HeartbeatInterval time.Duration

	// Revalidate, when non-nil, re-checks the caller's lifecycle state on
	// every heartbeat tick using the connection's request context (session
	// epoch, tenant disabled). A non-nil error closes the connection, so a
	// ban / unlink / tenant disable reaches sockets that outlive the
	// handshake instead of only the next connect. When the error wraps a
	// websocket.CloseError, the client gets its code and reason.
	Revalidate func(ctx context.Context) error

	// OnClose, when non-nil, runs after a socket that was open has closed.
	OnClose func()

	// AllowOrigin, when non-nil, accepts a browser Origin from another host
	// (the same check as CORS). Without it, or when it refuses, the WebSocket
	// library accepts only an Origin of the request's own host.
	AllowOrigin func(r *http.Request, origin string) bool

	// SlotTTL bounds how long a per-player slot survives without
	// refresh. Defaults to HeartbeatInterval*3 (so two missed refreshes
	// before reap).
	SlotTTL time.Duration

	// Drain, when non-nil, tracks this socket for the lifecycle contract so a
	// drain can count it and SIGTERM can close it with 1001 Going Away.
	Drain *Drain

	Logger *slog.Logger
}

// DefaultHeartbeatInterval is the production WebSocket ping (and lifecycle
// revalidation) cadence when Options.HeartbeatInterval is zero.
const DefaultHeartbeatInterval = 30 * time.Second

const maxReadSize = 1048576 // 1 MiB per inbound message

// ServeWS returns the HTTP handler that upgrades to a WebSocket and ties
// the connection into the Hub. The tenant + player middlewares must run
// first so the request context already carries both ids.
func ServeWS(opts Options) http.HandlerFunc {
	heartbeat := opts.HeartbeatInterval
	if heartbeat <= 0 {
		heartbeat = DefaultHeartbeatInterval
	}
	slotTTL := opts.SlotTTL
	if slotTTL <= 0 {
		slotTTL = heartbeat * 3
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return func(w http.ResponseWriter, r *http.Request) {
		tenantID, err := db.TenantFromContext(r.Context())
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		playerID, ok := playerauth.IDFromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var refreshPlayerSlot func(context.Context)

		// Per-player cap first: a single misbehaving player can't drain
		// the per-tenant budget for everyone else. The order matters —
		// failing the user-level cap before the tenant one means a
		// flapping user doesn't briefly hold a tenant slot before being
		// rejected.
		if opts.MaxPerPlayer > 0 && opts.Cache != nil {
			userKey := slotKeyForPlayer(tenantID, playerID)
			acquired, _, slotErr := opts.Cache.AcquireSlot(r.Context(), userKey, opts.MaxPerPlayer, slotTTL)
			if slotErr != nil {
				logger.Error("realtime: AcquireSlot (player) failed", "err", slotErr, "tenant_id", tenantID, "player_id", playerID)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if !acquired {
				http.Error(w, "too many connections for this user", http.StatusServiceUnavailable)
				return
			}
			defer func() {
				if rerr := opts.Cache.ReleaseSlot(context.Background(), userKey); rerr != nil {
					logger.Warn("realtime: ReleaseSlot (player) failed", "err", rerr, "tenant_id", tenantID, "player_id", playerID)
				}
			}()
			refreshPlayerSlot = appendRefresh(refreshPlayerSlot, func(ctx context.Context) {
				if rerr := opts.Cache.RefreshSlot(ctx, userKey, slotTTL); rerr != nil {
					logger.Warn("realtime: RefreshSlot (player) failed", "err", rerr, "tenant_id", tenantID, "player_id", playerID)
				}
			})
		}

		// Per-tenant CCU cap: tier-aware regional grants are leased from
		// PostgreSQL and consumed from process memory on the hot path.
		if opts.TenantCap != nil {
			key, _ := tenant.APIKeyFromContext(r.Context())
			caps := tenantCapLimits(key, opts.EnvMaxPerTenant)
			decision, capErr := opts.TenantCap.Acquire(r.Context(), tenantID, caps)
			switch {
			case capErr != nil:
				// The leased cap owns bounded emergency behavior. An error here is
				// not a routine grant-sync failure, so reject instead of failing open
				// without a reservation.
				logger.Error("realtime: tenant cap acquire failed",
					"err", capErr, "tenant_id", tenantID)
				w.Header().Set("Retry-After", strconv.Itoa(int(tenantCapRetryAfter.Seconds())))
				http.Error(w, "connection capacity unavailable", http.StatusServiceUnavailable)
				return
			case !decision.Allowed:
				w.Header().Set("Retry-After", strconv.Itoa(int(tenantCapRetryAfter.Seconds())))
				http.Error(w, "too many connections", http.StatusServiceUnavailable)
				return
			default:
				defer func() {
					if rerr := opts.TenantCap.Release(context.Background(), tenantID); rerr != nil {
						logger.Warn("realtime: tenant cap release failed", "err", rerr, "tenant_id", tenantID)
					}
				}()
			}
		}

		var acceptOpts websocket.AcceptOptions
		if origin := r.Header.Get("Origin"); origin != "" && opts.AllowOrigin != nil && opts.AllowOrigin(r, origin) {
			// Already approved; skip the library's same-host check.
			acceptOpts.InsecureSkipVerify = true
		}
		conn, err := websocket.Accept(w, r, &acceptOpts)
		if err != nil {
			logger.Warn("realtime: ws upgrade failed", "err", err)
			return
		}
		conn.SetReadLimit(maxReadSize)
		defer conn.CloseNow() //nolint:errcheck // best-effort cleanup

		if opts.OnClose != nil {
			defer opts.OnClose()
		}

		writer := &wsWriter{ws: conn}
		unregister := opts.Hub.Register(tenantID, playerID, writer)
		defer unregister()
		if opts.Drain != nil {
			defer opts.Drain.track(writer)()
		}

		runConnection(r.Context(), conn, heartbeat, refreshPlayerSlot, opts.Revalidate, logger)
	}
}

func appendRefresh(current func(context.Context), next func(context.Context)) func(context.Context) {
	if current == nil {
		return next
	}
	return func(ctx context.Context) {
		current(ctx)
		next(ctx)
	}
}

type realtimeConnection interface {
	Read(context.Context) (websocket.MessageType, []byte, error)
	Ping(context.Context) error
	Close(websocket.StatusCode, string) error
	CloseNow() error
}

type connectionTicker interface {
	C() <-chan time.Time
	Stop()
}

type connectionClock interface {
	Now() time.Time
	NewTicker(time.Duration) connectionTicker
}

type wallConnectionClock struct{}

func (wallConnectionClock) Now() time.Time {
	return time.Now()
}

func (wallConnectionClock) NewTicker(interval time.Duration) connectionTicker {
	return wallConnectionTicker{ticker: time.NewTicker(interval)}
}

type wallConnectionTicker struct {
	ticker *time.Ticker
}

func (t wallConnectionTicker) C() <-chan time.Time {
	return t.ticker.C
}

func (t wallConnectionTicker) Stop() {
	t.ticker.Stop()
}

// runConnection drives the per-client read loop alongside a heartbeat
// ticker. It returns when the client disconnects, the heartbeat ping or
// lifecycle revalidation fails, or ctx is cancelled.
func runConnection(ctx context.Context, conn realtimeConnection, heartbeat time.Duration, refreshSlots func(context.Context), revalidate func(context.Context) error, logger *slog.Logger) {
	runConnectionWithClock(ctx, conn, heartbeat, refreshSlots, revalidate, logger, wallConnectionClock{})
}

func runConnectionWithClock(ctx context.Context, conn realtimeConnection, heartbeat time.Duration, refreshSlots func(context.Context), revalidate func(context.Context) error, logger *slog.Logger, clock connectionClock) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	heartbeatErr := make(chan error, 1)
	go func() {
		err := runHeartbeatWithClock(ctx, conn, heartbeat, refreshSlots, revalidate, clock)
		if err != nil && !errors.Is(err, context.Canceled) {
			// Before the cancel, which ends the read and drops the socket.
			if frame, ok := errors.AsType[websocket.CloseError](err); ok {
				if closeErr := conn.Close(frame.Code, frame.Reason); closeErr != nil {
					logger.Debug("realtime: ws close frame", "err", closeErr)
				}
			}
			cancel()
			if closeErr := conn.CloseNow(); closeErr != nil {
				logger.Debug("realtime: ws close after heartbeat failure", "err", closeErr)
			}
		}
		heartbeatErr <- err
	}()

	var lastInboundRefresh time.Time
	var inboundRefreshed bool

	for {
		_, _, err := conn.Read(ctx)
		if err != nil {
			if !isExpectedCloseErr(err) {
				logger.Debug("realtime: ws read ended", "err", err)
			}
			cancel()
			if hbErr := <-heartbeatErr; hbErr != nil && !errors.Is(hbErr, context.Canceled) {
				logger.Debug("realtime: heartbeat ended", "err", hbErr)
			}
			return
		}
		// Inbound messages are currently ignored; lobby + chat handlers
		// are deferred.
		if refreshSlots == nil {
			continue
		}
		now := clock.Now()
		if inboundRefreshed && now.Sub(lastInboundRefresh) < heartbeat {
			continue
		}
		lastInboundRefresh = now
		inboundRefreshed = true
		refreshSlotsWithTimeout(ctx, heartbeat, refreshSlots)
	}
}

func runHeartbeatWithClock(ctx context.Context, conn realtimeConnection, interval time.Duration, refreshSlots func(context.Context), revalidate func(context.Context) error, clock connectionClock) error {
	t := clock.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C():
			pingCtx, cancel := context.WithTimeout(ctx, interval)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				return err
			}
			refreshSlotsWithTimeout(ctx, interval, refreshSlots)
			if revalidate != nil {
				revalCtx, revalCancel := context.WithTimeout(ctx, interval)
				err := revalidate(revalCtx)
				revalCancel()
				if err != nil {
					return err
				}
			}
		}
	}
}

func refreshSlotsWithTimeout(ctx context.Context, timeout time.Duration, refreshSlots func(context.Context)) {
	if refreshSlots == nil {
		return
	}
	refreshCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	refreshSlots(refreshCtx)
}

func isExpectedCloseErr(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return true
	}
	closeStatus := websocket.CloseStatus(err)
	return closeStatus == websocket.StatusNormalClosure || closeStatus == websocket.StatusGoingAway
}

// writeTimeout bounds a single frame write so a stuck or slow-draining socket
// (full send buffer, half-dead peer) can't block the sender — the matchmaker or
// invite goroutine — indefinitely. The write fails fast and the read loop reaps
// the connection.
const writeTimeout = 10 * time.Second

// wsWriter adapts a *websocket.Conn to the Hub's Writer seam. coder/websocket
// forbids concurrent writes to one connection, and a single player can be
// targeted by several subsystems at once (matchmaker, invites, presence), so
// mu serializes frames and Close on this socket.
type wsWriter struct {
	mu sync.Mutex
	ws *websocket.Conn
}

// Write ignores the end of ctx: the library closes the socket when the context
// of a write ends, and the sender can be the request of another player.
func (w *wsWriter) Write(ctx context.Context, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	return w.ws.Write(ctx, websocket.MessageText, data)
}

func (w *wsWriter) Close() error {
	return w.closeWith(websocket.StatusNormalClosure, "")
}

func (w *wsWriter) closeWith(code websocket.StatusCode, reason string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ws.Close(code, reason)
}

func slotKeyForPlayer(tenantID, playerID int64) string {
	return "realtime:tenant:" + strconv.FormatInt(tenantID, 10) + ":user:" + strconv.FormatInt(playerID, 10)
}

// tenantCapRetryAfter is advertised to a rejected client so its SDK backs off
// before retrying, per the "try again later" semantics of the CCU cap.
const tenantCapRetryAfter = 5 * time.Second

// tenantCapLimits resolves the per-tenant connection envelope. A deployment-
// wide environment cap has highest priority for the self-hosted escape hatch;
// otherwise the override resolved with the API key wins over the compiled
// class default. A missing key safely resolves to Tier0's smallest envelope.
func tenantCapLimits(key tenant.APIKey, envOverride int64) ratelimit.CapLimits {
	if envOverride > 0 {
		return ratelimit.CapLimits{Sustained: envOverride, Ceiling: envOverride}
	}
	if key.ConnectionLimits != nil {
		return ratelimit.CapLimits{
			Sustained: key.ConnectionLimits.Sustained,
			Ceiling:   key.ConnectionLimits.Ceiling,
		}
	}
	return ratelimit.ConnectionCapForClass(key.Tier)
}
