package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/realtime"
	"github.com/automoto/gg-scale/internal/tenant"
)

func requireAPIKeyPermission(d Deps, obj, act string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if d.RBAC == nil {
				http.Error(w, "authorization unavailable", http.StatusInternalServerError)
				return
			}
			key, ok := tenant.APIKeyFromContext(r.Context())
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			allowed, err := d.RBAC.CanAPIKey(key, obj, act)
			if err != nil {
				http.Error(w, "authorization check failed", http.StatusInternalServerError)
				return
			}
			if !allowed {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// lifecycleCloseReason is the metric label of an error of wsConnState.check.
func lifecycleCloseReason(err error) string {
	switch {
	case errors.Is(err, errRealtimeUnverifiable):
		return observability.RealtimeCloseUnverifiable
	case errors.Is(err, errRealtimeTokenEnded):
		return observability.RealtimeCloseTokenEnded
	case errors.Is(err, errRealtimeSignedOut):
		return observability.RealtimeCloseSignedOut
	}
	return observability.RealtimeCloseRevoked
}

// realtimeHandler returns the /v1/ws handler, or nil when realtime is off.
// The caller puts the authentication in front of it (headers or a ticket).
func realtimeHandler(d Deps) http.HandlerFunc {
	if d.Hub == nil {
		return nil
	}
	heartbeat := d.RealtimeHeartbeat
	if heartbeat <= 0 {
		heartbeat = realtime.DefaultHeartbeatInterval
	}
	var lifecycle *wsLifecycle
	if d.Pool != nil {
		lifecycle = newWSLifecycle(d, heartbeat)
	}
	base := realtime.Options{
		Hub:               d.Hub,
		Cache:             d.Cache,
		TenantCap:         d.TenantConnectionCap,
		EnvMaxPerTenant:   d.RealtimeMaxPerTenant,
		MaxPerPlayer:      d.RealtimeMaxPerPlayer,
		HeartbeatInterval: heartbeat,
		AllowOrigin:       d.origins.allowOrigin,
		Drain:             d.RealtimeDrain,
	}
	return func(w http.ResponseWriter, req *http.Request) {
		opts := base
		if lifecycle != nil {
			if st, ok := lifecycle.register(req.Context()); ok {
				defer lifecycle.unregister(st)
				opts.OnClose = func() { lifecycle.presence.end(st) }
				grace := lifecycle.grace()
				// Pure in-memory per heartbeat: the sweeper does the batched
				// DB work; the connection just reads its verdict. A non-nil
				// error fires once — the connection closes on it — so the
				// log/metric below record each lifecycle close exactly once,
				// with its reason.
				opts.Revalidate = func(context.Context) error {
					err := st.check(grace)
					if err == nil {
						return nil
					}
					reason := lifecycleCloseReason(err)
					d.Metrics.RealtimeLifecycleClose(reason)
					slog.InfoContext(req.Context(), "realtime: closing socket on lifecycle revalidation",
						"reason", reason, "err", err, "tenant_id", st.tenantID, "player_id", st.playerID)
					return err
				}
			}
		}
		realtime.ServeWS(opts)(w, req)
	}
}

// passwordResetInsertTimeout limits the insert of a forgot-password job.
const passwordResetInsertTimeout = 5 * time.Second

// passwordResetEnqueuer binds the shared durable-job insert hook to one auth
// surface. Returns nil when no job queue is wired, which tells the web
// handler to fall back to in-process delivery. The job is unique by its
// args, and the account lookup ignores letter case, so the address goes in
// one form. The insert does not end with the request: a client that hangs up
// must not lose the job.
func passwordResetEnqueuer(d Deps, surface string) func(context.Context, string) error {
	if d.EnqueuePasswordReset == nil {
		return nil
	}
	return func(ctx context.Context, email string) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), passwordResetInsertTimeout)
		defer cancel()
		return d.EnqueuePasswordReset(ctx, surface, strings.ToLower(strings.TrimSpace(email)))
	}
}
