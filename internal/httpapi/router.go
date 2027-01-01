// Package httpapi assembles the ggscale-server HTTP router. The /v1 subtree
// holds all real routes; everything outside falls through to chi's NotFound
// (returning 404). /metrics is mounted at root and is intentionally
// versionless.
package httpapi

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/cache"
	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/gamesession"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/lifecycle"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/middleware"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/party"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/players"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/realtime"
	"github.com/automoto/gg-scale/internal/relay"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/serverlist"
	"github.com/automoto/gg-scale/internal/steamauth"
	"github.com/automoto/gg-scale/internal/storagelimit"
	"github.com/automoto/gg-scale/internal/tenant"
	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/webassets"
)

// Deps carries values the router needs but doesn't construct.
//
// Pool / Lookup / Limiter / Signer are all required to mount the
// tenant-protected /v1/auth/* subgroup. When any is nil, only the public
// /v1/healthz + /metrics routes are mounted — useful for unit tests that
// don't need authenticated paths.
type Deps struct {
	// playerInviter sends player invites for management tokens. NewRouter
	// builds it from the other Deps.
	playerInviter *projectadmin.PlayerInviter
	// tenantWrites limits the transactions that lock the row of one tenant. It
	// is built from TenantWritesMaxParallel. The game API, the control panel
	// and the player site share it.
	tenantWrites *db.TxLimit
	// TenantWritesMaxParallel is how many of these transactions of one tenant
	// run at the same time; 0 uses the default (8).
	TenantWritesMaxParallel int
	// PartyEnqueueEnabled lets party leaders queue and rematch. When false,
	// both return 503 party_enqueue_disabled.
	PartyEnqueueEnabled bool
	// PlayerSignupDisabled makes POST /v1/auth/signup return 403.
	PlayerSignupDisabled bool
	// PartyCodeLimits bound wrong party-code guesses. Zero fields use
	// party.DefaultCodeLimits.
	PartyCodeLimits party.CodeLimits
	Version         string
	Commit          string
	// Release is the build version, such as v0.9.76. The MCP server reports
	// it in serverInfo.
	Release string

	// RequestTimeout bounds non-streaming requests; 0 disables the deadline
	// middleware (used by unit-test fixtures). WebSocket paths are exempt.
	RequestTimeout time.Duration

	Pool *db.Pool
	// ReadPool serves staleness-tolerant reads. nil defaults to Pool, so a
	// deployment without a replica (or a test fixture) routes reads to the
	// primary unchanged.
	ReadPool *db.Pool
	Lookup   tenant.Lookup
	Limiter  ratelimit.Limiter
	// RateLimitOverrides (may be nil) supplies per-tenant/project rate-limit
	// overrides. Wrap the DB store in a CachedOverrideStore.
	RateLimitOverrides ratelimit.OverrideStore
	// TokenIPLimits (may be nil) overrides the tier→per-IP bucket derivation
	// for the token auth routes; nil uses ratelimit.TokenIPLimitsForTier.
	TokenIPLimits func(tenant.Tier) ratelimit.Limits
	// CodeMailIPMaxPerHour limits the requests that can mail a code (signup,
	// email link, password reset request, verify resend, an email change in
	// a profile) for each source address. 0 means no limit.
	CodeMailIPMaxPerHour int
	// AnonymousIPLimits is the bucket of anonymous sign-in for each tenant
	// and source address, on top of the token limiter. A rate of 0 means no
	// limit.
	AnonymousIPLimits ratelimit.Limits
	// StorageMaxValueBytes is the platform default cap on a storage object's
	// value; 0 uses the compiled fallback (1 MiB).
	StorageMaxValueBytes int64
	// StorageValueCeilingBytes is the highest value size that an override may
	// allow; 0 uses the compiled fallback (16 MiB).
	StorageValueCeilingBytes int64
	// DeleteGracePeriod is how long a requested player deletion stays
	// cancellable before the purge sweep hard-deletes the data; 0 uses the
	// compiled fallback (30 days).
	DeleteGracePeriod time.Duration
	// StorageLimits (may be nil) resolves per-tenant/project storage-size
	// overrides on top of StorageMaxValueBytes.
	StorageLimits storagelimit.LimitStore
	// ProxyTrust resolves the real client IP for per-IP limits when the server
	// is behind a trusted reverse proxy / load balancer. nil = RemoteAddr only.
	ProxyTrust *ratelimit.ProxyTrust
	Signer     *auth.Signer
	// SessionEpochValidator overrides the default uncached Postgres validator.
	// Production supplies one shared cached validator for HTTP and both WS auth
	// paths; the server-side verify endpoint deliberately does not use it.
	SessionEpochValidator playerauth.EpochValidator
	Mailer                mailer.Mailer
	MailFrom              string
	// EnqueuePasswordReset inserts the durable forgot-password delivery job
	// (jobs.PasswordResetEmailArgs). nil = no job queue; the web handlers
	// fall back to in-process delivery.
	EnqueuePasswordReset func(ctx context.Context, surface, email string) error
	// Turnstile is the human check on the public forms that mail a typed
	// address and on the login forms. nil = off.
	Turnstile *turnstile.Verifier
	// TwoFactor encrypts TOTP secrets and signs 2FA pending cookies for the
	// control panel and player surfaces. nil = 2FA enrollment unavailable.
	TwoFactor *twofactor.Cipher
	// CredentialCipher seals stored provider credentials (e.g. the Steam Web
	// API key) at rest and unseals them on read. nil reads values as stored
	// (unit tests; legacy plaintext rows).
	CredentialCipher *secretseal.Cipher
	// SteamAuth verifies Steam session tickets for POST /v1/auth/steam. nil
	// defaults to the production Valve client; tests inject a fake.
	SteamAuth steamauth.Verifier
	// EmailVerifySigningKey signs verification cookies for both web surfaces.
	EmailVerifySigningKey []byte
	// ControlPanelCSRFKey is the HMAC key of the control panel CSRF token.
	ControlPanelCSRFKey []byte
	Cache               cache.Store
	// APIKeyCache is the cache behind Lookup, when Lookup is cached. Write
	// paths that change a key or its tenant drop entries from it. nil is a
	// no-op.
	APIKeyCache *tenant.KeyCache
	Registry    *prometheus.Registry
	// Metrics carries the business/health counters. nil is a no-op (unit tests).
	Metrics *observability.Metrics
	RBAC    *rbac.Authorizer
	Now     func() time.Time

	// Fleet is the allocator for game-server slots. nil until a backend is
	// wired. The matchmaker checks for nil and degrades to a not-implemented
	// error when unset.
	Fleet *fleet.Manager

	// Hub fans WS messages out to connected players. nil disables /v1/ws.
	Hub                  *realtime.Hub
	RealtimeMaxPerTenant int64
	RealtimeMaxPerPlayer int64
	// PresenceOfflineAfter is how long after its last live connection closed a
	// player reads as offline. 0 means 90 seconds.
	PresenceOfflineAfter time.Duration
	// RealtimeHeartbeat overrides the WS heartbeat/revalidation interval.
	// Zero uses the production default (30s); tests shorten it.
	RealtimeHeartbeat time.Duration
	// TenantConnectionCap coordinates regional capacity through PostgreSQL
	// leases while keeping socket admission in process memory.
	TenantConnectionCap ratelimit.ConnectionCap

	// Matchmaker is the ticket queue. nil disables /v1/matchmaker/*.
	Matchmaker matchmaker.Queue
	// MatchmakerTicketTTL bounds how long a queued ticket lives. 0
	// disables expiry.
	MatchmakerTicketTTL time.Duration

	// GameSessions creates game sessions (shared with the matchmaker
	// worker's game_session mode).
	GameSessions *gamesession.Service

	// ServerList has the game servers of the server-browser endpoint. nil
	// disables /v1/fleets/*.
	ServerList *serverlist.Store

	// RelayIssuer mints TURN-REST credentials. nil disables /v1/relay/*.
	RelayIssuer *relay.Issuer
	// RelayNodes picks the relay URLs each credential set lists. nil lists
	// none, so credential requests get 503.
	RelayNodes RelayNodeSelector
	// RelayRegion is the relay region used when a credential request names
	// none. It is the server's APP_REGION.
	RelayRegion string
	// RelayNodeAdmin backs the platform-admin relay node routes. They mount
	// only when it and PlatformAdminToken are both set.
	RelayNodeAdmin RelayNodeAdmin
	// PlatformAdminToken guards the platform-admin API (/v1/admin/*). Empty
	// leaves it unmounted.
	PlatformAdminToken string
	// RelayMeter enforces the per-class monthly relay-session allowance at
	// credential issuance. nil disables metering (unit tests).
	RelayMeter RelayMeter
	// RelayMoveChecker says whether a TURN URL belongs to a draining node.
	// nil treats every move_from as a new session.
	RelayMoveChecker RelayMoveChecker

	ControlPanel          controlpanel.Config
	ControlPanelBootstrap *controlpanel.Bootstrap
	// BillingHandoffKey signs the control panel's short-lived billing upgrade
	// handoff tokens. nil = no upgrade link renders.
	BillingHandoffKey []byte
	// ControlPanelPluginInfo is the closure the admin/plugins page calls to
	// snapshot the running fleet plugin. nil when no plugin backend is
	// configured — the page renders "no plugin backend" in that case.
	ControlPanelPluginInfo func() *controlpanel.PluginSnapshot
	// FleetOperatorRelease is the release of a server that no backend of this
	// server can stop, for the platform admin page. nil = no fleet.
	FleetOperatorRelease *fleet.OperatorRelease

	// Players controls whether the player-facing /v1/players/p/{projectID}/
	// site is mounted.
	Players players.Config

	// CORSAllowedOrigins lists the origins the API router answers preflight
	// from. Empty in dev falls back to "*"; config.Validate refuses an
	// empty list in production.
	CORSAllowedOrigins []string

	// MetricsAuthToken, when non-empty, gates /metrics behind a bearer token.
	// Empty leaves /metrics open (dev / explicitly-unauthenticated deployments).
	MetricsAuthToken string

	// ManagementAPIEnabled mounts POST /mcp for coding agents and the
	// /v1/project operations (FEATURE_MANAGEMENT_API_ENABLED).
	// ManagementTokenRatePerSecond /
	// ManagementTokenBurst set the per-token bucket.
	ManagementAPIEnabled         bool
	ManagementTokenRatePerSecond float64
	ManagementTokenBurst         float64
	// ManagementTokenCacheTTL is how long a successful token check is kept.
	// Zero caches nothing.
	ManagementTokenCacheTTL time.Duration
	// ManagementTokenCacheMaxEntries is the most checks the cache keeps.
	ManagementTokenCacheMaxEntries int
	// ManagementAuthFailuresPerMinute / ManagementAuthFailureBurst set the
	// per-IP bucket for failed token authentications. Zero uses the
	// managementtoken package default.
	ManagementAuthFailuresPerMinute float64
	ManagementAuthFailureBurst      float64
	// ManagementMaxProjectAPIKeys limits the create_api_key operation, and
	// CORSMaxProjectOrigins the set_allowed_origins operation. Config
	// validation refuses 0 or less for both.
	ManagementMaxProjectAPIKeys int64
	CORSMaxProjectOrigins       int
	// CORSOriginCacheTTL mirrors CORS_ORIGIN_CACHE_TTL and
	// LeaderboardTopCacheTTL mirrors LEADERBOARD_TOP_CACHE_TTL. 0 uses the
	// default.
	CORSOriginCacheTTL     time.Duration
	LeaderboardTopCacheTTL time.Duration

	// EntitlementAPIToken, when non-empty, mounts the internal declarative
	// entitlement API at /internal/entitlements behind this bearer token —
	// outside /v1, so it never enters openapi.yaml or the SDKs. Empty (the
	// default) leaves the surface unmounted entirely.
	EntitlementAPIToken string

	// Lifecycle, when non-nil, mounts /readyz and the /lifecycle routes at
	// root next to /metrics. Operators keep them off the public edge the same
	// way they keep /metrics off it.
	Lifecycle *lifecycle.Controller
	// RealtimeDrain, when non-nil, tracks open /v1/ws sockets and refuses new
	// upgrades with 503 while the process drains.
	RealtimeDrain *realtime.Drain

	// origins is built by NewRouter from CORSAllowedOrigins and the project
	// origin lists; it serves the CORS handler and the WebSocket upgrade.
	origins *originSet
}

// leaderboardTopTTL is how long a memoised top-N reply is kept.
func (d Deps) leaderboardTopTTL() time.Duration {
	if d.LeaderboardTopCacheTTL > 0 {
		return d.LeaderboardTopCacheTTL
	}
	return defaultLeaderboardTopTTL
}

func (d Deps) hasAuthDeps() bool {
	return d.Pool != nil && d.Lookup != nil && d.Limiter != nil && d.Signer != nil
}

// panicRecover catches panics escaping any HTTP handler and turns them
// into 500s instead of letting net/http kill the connection without a
// response. Logs include the stack trace so the operator can locate the
// fault from the access-log slog entry alone.
func panicRecover() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rv := recover(); rv != nil {
					slog.Error("panic in handler", "panic", fmt.Sprintf("%v", rv), "stack", string(debug.Stack()))
					http.Error(w, "internal error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// NewRouter builds the ggscale-server HTTP handler.
func NewRouter(d Deps) http.Handler {
	d.tenantWrites = db.NewTxLimit(cmp.Or(d.TenantWritesMaxParallel, defaultTenantWritesMaxParallel))
	reg := d.Registry
	if reg == nil {
		reg = prometheus.NewRegistry()
		reg.MustRegister(collectors.NewGoCollector())
		reg.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	}
	epochCache, _ := d.SessionEpochValidator.(*playerauth.CachedEpochValidator)
	if d.Pool != nil {
		d.playerInviter = newPlayerInviter(d, reg)
	}
	// The session service is a stateless pool wrapper; default it so
	// callers (and test fixtures) only override when sharing an instance
	// with the matchmaker worker matters.
	if d.GameSessions == nil && d.Pool != nil {
		d.GameSessions = gamesession.NewService(d.Pool)
	}
	if d.SteamAuth == nil {
		d.SteamAuth = steamauth.New()
	}
	// No replica configured (or a test fixture): read-heavy handlers fall back
	// to the primary, so behavior is identical to a single-pool deployment.
	if d.ReadPool == nil {
		d.ReadPool = d.Pool
	}

	// humaCfg carries the single OpenAPI document every migrated /v1 group
	// accumulates operations into (see humaapi.go). Groups bind their own
	// humachi adapter to it via groupAPI.
	humaCfg := newHumaConfig(d.Version)

	r := chi.NewRouter()
	r.Use(panicRecover())
	allowedOrigins := d.CORSAllowedOrigins
	if len(allowedOrigins) == 0 {
		// Dev fallback: wildcard. config.Validate rejects this in prod.
		allowedOrigins = []string{"*"}
	}
	d.origins = newOriginSet(allowedOrigins, func(ctx context.Context) ([]string, error) {
		if d.Pool == nil {
			return nil, nil
		}
		return projectadmin.AllProjectOrigins(ctx, d.Pool)
	}, projectadmin.OriginCacheTTL(d.CORSOriginCacheTTL))
	r.Use(cors.Handler(cors.Options{
		// AllowOriginFunc replaces AllowedOrigins: it covers the env list
		// and the project lists.
		AllowOriginFunc:  d.origins.allowOrigin,
		AllowedMethods:   []string{"GET", "POST", "PATCH", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Authorization", "Content-Type", "X-Session-Token", "X-Request-Id", "If-Match", "If-None-Match"},
		ExposedHeaders:   []string{"X-Request-Id", "X-API-Version", "Retry-After", "ETag"},
		AllowCredentials: false,
		MaxAge:           300,
	}))
	metricsHandler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg})
	// A shared-secret guard for Prometheus scraping, deliberately separate
	// from the tenant API keys: a scraper is not a tenant.
	r.Handle("/metrics", lifecycle.RequireBearer(d.MetricsAuthToken, metricsHandler))
	if d.Lifecycle != nil {
		d.Lifecycle.Mount(r)
	}
	r.Get("/favicon.ico", webassets.FaviconHandler())
	mountInternalAPI(r, d)

	// One observability middleware for /v1 and /mcp: it registers its
	// collectors on reg, so it can be built only once.
	observe := middleware.NewObservability(reg)
	// One switch and one token Deps for /mcp and /v1/project.
	managementAPI := d.ManagementAPIEnabled && d.Pool != nil && d.Limiter != nil && d.RBAC != nil
	tokenDeps := managementtoken.Deps{
		Pool:                  d.Pool,
		RBAC:                  d.RBAC,
		Limiter:               d.Limiter,
		ProxyTrust:            d.ProxyTrust,
		TokenRatePerSecond:    d.ManagementTokenRatePerSecond,
		TokenBurst:            d.ManagementTokenBurst,
		AuthFailuresPerMinute: d.ManagementAuthFailuresPerMinute,
		AuthFailureBurst:      d.ManagementAuthFailureBurst,
		Cache:                 managementtoken.NewCache(d.ManagementTokenCacheTTL, d.ManagementTokenCacheMaxEntries),
		Now:                   d.Now,
	}

	r.Route("/v1", func(r chi.Router) {
		r.Use(middleware.NewRequestID())
		r.Use(middleware.NewVersion(d.Version, reg))
		r.Use(observe)
		if d.RequestTimeout > 0 {
			r.Use(middleware.NewRequestDeadline(d.RequestTimeout))
		}
		registerHealthz(groupAPI(r, humaCfg), d)
		// Platform-admin API: a static operator token, not a tenant key.
		if d.PlatformAdminToken != "" && d.RelayNodeAdmin != nil {
			r.Group(func(r chi.Router) {
				r.Use(func(next http.Handler) http.Handler { return lifecycle.RequireBearer(d.PlatformAdminToken, next) })
				registerAdminRelayNodes(groupAPI(r, humaCfg), d)
			})
		}
		// Project management API: a management token, not an API key. The
		// same switch as /mcp.
		if managementAPI {
			r.Group(func(r chi.Router) {
				r.Use(managementtoken.SameOrigin)
				r.Use(managementtoken.Middleware(tokenDeps, "api"))
				registerProjectManagementRoutes(groupAPI(r, humaCfg), d)
			})
		}
		// Shared front-end assets (Pico, stylesheet, fonts) for both the
		// control panel and player surfaces. Mounted unconditionally so player
		// pages stay styled even when the control panel is disabled.
		r.Mount("/assets", webassets.Handler())
		if d.ControlPanel.Enabled() {
			r.Mount("/control-panel", controlpanel.New(controlpanel.Deps{
				Pool:                 d.Pool,
				TenantWrites:         d.tenantWrites,
				Cache:                d.Cache,
				ManagementTokenCache: tokenDeps.Cache,
				OriginsChanged:       d.origins.drop,
				APIKeyCache:          d.APIKeyCache,
				SessionEpochCache:    epochCache,
				Limiter:              d.Limiter,
				RateLimitOverrides:   d.RateLimitOverrides,
				ConnectionEnvMax:     d.RealtimeMaxPerTenant,
				ProxyTrust:           d.ProxyTrust,
				Registry:             reg,
				Metrics:              d.Metrics,
				Config:               d.ControlPanel,
				Bootstrap:            d.ControlPanelBootstrap,
				Mailer:               d.Mailer,
				Fleet:                d.Fleet,
				RBAC:                 d.RBAC,
				PluginInfo:           d.ControlPanelPluginInfo,
				OperatorRelease:      d.FleetOperatorRelease,
				TwoFactor:            d.TwoFactor,
				CredentialCipher:     d.CredentialCipher,
				VerifySigningKey:     d.EmailVerifySigningKey,
				CSRFKey:              d.ControlPanelCSRFKey,
				StorageLimits:        d.StorageLimits,
				BillingHandoffKey:    d.BillingHandoffKey,
				EnqueuePasswordReset: passwordResetEnqueuer(d, jobs.PasswordResetSurfaceControlPanel),
				Turnstile:            d.Turnstile,
			}))
		}
		if d.Players.Enabled() && d.Pool != nil {
			r.Mount("/players", players.New(players.Deps{
				Pool:                 d.Pool,
				TenantWrites:         d.tenantWrites,
				Mailer:               d.Mailer,
				MailFrom:             d.MailFrom,
				Config:               d.Players,
				Limiter:              d.Limiter,
				ProxyTrust:           d.ProxyTrust,
				Registry:             reg,
				Metrics:              d.Metrics,
				SessionEpochCache:    epochCache,
				TwoFactor:            d.TwoFactor,
				VerifySigningKey:     d.EmailVerifySigningKey,
				EnqueuePasswordReset: passwordResetEnqueuer(d, jobs.PasswordResetSurfacePlayerAccount),
				Turnstile:            d.Turnstile,
			}))
		}
		// One-click invite-email unsubscribe. Mounted independently of the
		// player site so the link in an invite email always resolves. Behind
		// the signed-out per-IP cap like every other public surface: the
		// signed token gates WHO can suppress an address, the limiter bounds
		// how often a valid token can be replayed into database writes.
		if d.Pool != nil && len(d.EmailVerifySigningKey) > 0 {
			r.Group(func(r chi.Router) {
				if d.Limiter != nil {
					r.Use(ratelimit.NewIPLimiter(d.Limiter, ratelimit.AuthIPRate, ratelimit.AuthIPBurst, d.ProxyTrust, reg))
				}
				r.Mount("/unsubscribe", players.NewUnsubscribeHandler(d.Pool, d.EmailVerifySigningKey))
			})
		}

		if d.hasAuthDeps() {
			// /v1/ws takes the API key and session from headers (native
			// clients) or a one-time ticket (browsers), so it carries its own
			// authentication instead of the group middleware below.
			if ws := realtimeHandler(d); ws != nil {
				var route http.Handler = realtimeRoute(d, ws, reg)
				if d.RealtimeDrain != nil {
					// Ahead of authentication, so a refused client spends no
					// one-time ticket.
					route = d.RealtimeDrain.Guard(route)
				}
				r.Get("/ws", route.ServeHTTP)
			}
			r.Group(func(r chi.Router) {
				r.Use(tenant.NewLimited(d.Lookup, ratelimit.NewBadKeyLimiter(d.Limiter, d.ProxyTrust, reg)))
				r.Use(ratelimit.New(d.Limiter, d.RateLimitOverrides, reg))
				registerRemoteConfig(groupAPI(r, humaCfg), d)

				// /v1/auth/* — tenant-scoped, player-anonymous (api_key
				// suffices). signup/verify/login keep the fixed per-IP cap:
				// bcrypt (~250ms CPU per attempt) is an absolute cost no
				// tier should scale. The token routes swap that cap
				// (which bound them ~6000× below advertised tier rates)
				// for a tier-scaled per-(tenant, IP) cap on publishable
				// keys — see ratelimit.NewTokenIPLimiter for the threat
				// model and the secret-key exemption.
				authIPLimit := ratelimit.NewIPLimiter(d.Limiter, ratelimit.AuthIPRate, ratelimit.AuthIPBurst, d.ProxyTrust, reg)
				// The four operations where each request can mail a code
				// share one hourly bucket for each source address, after the
				// caps that they have for other reasons. An email change in
				// a profile takes from the same bucket in its handler.
				codeMailLimit := ratelimit.NewCodeMailIPLimiter(d.Limiter, d.CodeMailIPMaxPerHour, d.ProxyTrust, reg)
				r.Group(func(r chi.Router) {
					r.Use(authIPLimit)
					registerAuthPasswordRoutes(groupAPI(r, humaCfg), groupAPI(r.With(codeMailLimit), humaCfg), d)
					// Verify works with or without a session. A session
					// header that is not valid is refused, never ignored.
					r.Group(func(r chi.Router) {
						r.Use(playerauth.Optional(d.Signer, sessionEpochValidator(d)))
						registerAuthVerifyRoute(groupAPI(r, humaCfg), d)
					})
				})
				r.Group(func(r chi.Router) {
					r.Use(ratelimit.NewTokenIPLimiter(d.Limiter, d.TokenIPLimits, d.ProxyTrust, reg))
					// Anonymous sign-in makes a new player with no proof, so
					// it has its own bucket after the token bucket.
					anonymousLimit := ratelimit.NewAnonymousIPLimiter(d.Limiter, d.AnonymousIPLimits, d.ProxyTrust, reg)
					registerAuthTokenRoutes(groupAPI(r, humaCfg), groupAPI(r.With(anonymousLimit), humaCfg), d)
				})

				r.Group(func(r chi.Router) {
					r.Use(tenant.RequireKeyType(tenant.KeyTypeSecret))
					// /v1/server/player-sessions/verify — server-tier endpoint
					// used by game-server workloads to verify a player's session
					// token (the request body) under their own API-key auth
					// (the Authorization header). Secret key AND the RBAC
					// permission, so a publishable key (embedded in shipped game
					// binaries) can't be used as a session-validity oracle, even
					// with a per-key grant.
					r.Group(func(r chi.Router) {
						r.Use(requireAPIKeyPermission(d, rbac.ObjectPlayer, rbac.ActionVerify))
						registerPlayerSessionVerify(groupAPI(r, humaCfg), d)
					})
					// Server-tier remote-address read: a game server reads a
					// linked player's opaque endpoint for that project. Secret
					// keys only — publishable keys never reach this group.
					registerServerRemoteAddr(groupAPI(r, humaCfg), d)
					// Server-tier player actions: score submission and storage
					// for a player named by id. RBAC on top of the key-type
					// gate, mirroring the player-session submit route.
					r.Group(func(r chi.Router) {
						r.Use(requireAPIKeyPermission(d, rbac.ObjectLeaderboard, rbac.ActionSubmit))
						registerServerLeaderboardSubmit(groupAPI(r, humaCfg), d)
					})
					r.Group(func(r chi.Router) {
						r.Use(requireAPIKeyPermission(d, rbac.ObjectStorage, rbac.ActionManage))
						registerServerStorageRoutes(groupAPI(r, humaCfg), d)
					})
					if d.ServerList != nil {
						r.Group(func(r chi.Router) {
							r.Use(tenant.RequireKeyScope(tenant.ScopeFleet))
							registerFleetHeartbeat(groupAPI(r, humaCfg), d)
						})
					}
				})

				// Player authenticated: requires X-Session-Token JWT.
				r.Group(func(r chi.Router) {
					r.Use(playerauth.New(d.Signer, sessionEpochValidator(d)))
					r.Use(ratelimit.NewPlayerLimiter(d.Limiter, ratelimit.PlayerRate, ratelimit.PlayerBurst, reg))

					if d.Matchmaker != nil {
						r.Group(func(r chi.Router) {
							r.Use(tenant.RequireKeyScope(tenant.ScopeMatchmaker))
							registerMatchmakerRoutes(groupAPI(r, humaCfg), d)
							registerPartyRoutes(groupAPI(r, humaCfg), d)
						})
					}

					if d.ServerList != nil {
						r.Group(func(r chi.Router) {
							r.Use(tenant.RequireKeyScope(tenant.ScopeFleet))
							registerFleetServersList(groupAPI(r, humaCfg), d)
						})
					}
					if d.RelayIssuer != nil {
						r.Group(func(r chi.Router) {
							r.Use(tenant.RequireKeyScope(tenant.ScopeP2PRelay))
							registerRelay(groupAPI(r, humaCfg), d)
						})
					}

					// Typed huma operations. The adapter binds to this
					// same player-authenticated chi group, so
					// tenant/session/rate-limit middleware still runs
					// ahead of every handler.
					papi := groupAPI(r, humaCfg)
					// Email and Steam link, password change, disable and delete
					// hash or compare a password, so they share the fixed per-IP
					// cap of signup and login. A session is free to get
					// (anonymous sign-in), so the per-player cap alone does
					// not bound that CPU.
					r.Group(func(r chi.Router) {
						r.Use(authIPLimit)
						bcryptAPI := groupAPI(r, humaCfg)
						registerAuthLinkRoutes(bcryptAPI, groupAPI(r.With(codeMailLimit), humaCfg), d)
						registerAuthAccountRoutes(bcryptAPI, d)
					})
					registerPresence(papi, d)
					registerGameInvites(papi, d)
					registerProfileRoutes(papi, d)
					registerPlayerLookupRoutes(papi, d)
					registerFriendCodeRoutes(papi, d)
					registerStorageRoutes(papi, d)
					registerLeaderboardReadRoutes(papi, d)
					registerLeaderboardDiscoveryRoutes(papi, d)
					registerLeaderboardPeriodRoutes(papi, d)
					registerFriendRoutes(papi, d)
					registerRemoteAddrRoutes(papi, d)
					registerGameSessionRoutes(papi, d)
					if d.Hub != nil {
						registerRealtimeTicket(papi, d)
					}

					// Score submission authorizes in the handler, not here:
					// boards are server-authoritative (secret key) by
					// default, but a board may opt in to publishable-key
					// client submissions, and that flag is per-board data
					// the router cannot see. The player session in
					// X-Session-Token still identifies the subject.
					registerLeaderboardSubmit(papi, d)
				})
			})
		}
	})

	// MCP transport for coding agents: the /v1/project operations as tools.
	// A root-level group, not inside /v1, because a tool call sends the full
	// /v1/project path back through this group's router. The inner request
	// runs the /v1 middleware and the token middleware again.
	if managementAPI {
		r.Group(func(r chi.Router) {
			r.Use(middleware.NewRequestID())
			r.Use(observe)
			if d.RequestTimeout > 0 {
				r.Use(middleware.NewRequestDeadline(d.RequestTimeout))
			}
			r.Use(managementtoken.SameOrigin)
			r.Use(chimw.RequestSize(mcpMaxBodyBytes))
			r.Use(managementtoken.Middleware(tokenDeps, "mcp"))
			// After the /v1 routes, so the table operations are registered.
			r.Use(strictToolArguments(humaCfg.OpenAPI))
			attachManagementMCP(groupAPI(r, humaCfg), cmp.Or(d.Release, "dev"))
		})
	}

	return r
}
