package controlpanel

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/automoto/gg-scale/internal/cache"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/sso"
	"github.com/automoto/gg-scale/internal/storagelimit"
	"github.com/automoto/gg-scale/internal/tenant"
	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/verifycode"
	"github.com/automoto/gg-scale/internal/webassets"
	"github.com/automoto/gg-scale/internal/webutil"
)

//go:embed static
var staticFS embed.FS

// Deps groups everything controlpanel.New needs. Using a struct (instead
// of seven positional params) keeps the call site readable as
// dependencies grow.
type Deps struct {
	Pool *db.Pool
	// TenantWrites limits the transactions that lock the row of one tenant.
	// nil = no limit (unit tests).
	TenantWrites *db.TxLimit
	Cache        cache.Store
	// APIKeyCache (may be nil) is the server's API key cache. A write that
	// changes a key or its tenant drops the tenant's entries from it.
	APIKeyCache *tenant.KeyCache
	// SessionEpochCache (may be nil) is this process's player epoch cache. An
	// epoch bump drops the player from it once the write commits.
	SessionEpochCache *playerauth.CachedEpochValidator
	// ManagementTokenCache (may be nil) is the server's management token
	// cache. A token revoke or a tenant write drops it.
	ManagementTokenCache *managementtoken.Cache
	// OriginsChanged (may be nil) runs after a saved browser origin list, so
	// the API router reloads its CORS origins at once.
	OriginsChanged func()
	Limiter        ratelimit.Limiter
	// RateLimitOverrides (may be nil) supplies per-tenant/project invite-limit
	// overrides to the invite throttle.
	RateLimitOverrides ratelimit.OverrideStore
	// ConnectionEnvMax is REALTIME_MAX_PER_TENANT. A positive value supersedes
	// tenant overrides, so the control panel displays it and disables writes.
	ConnectionEnvMax int64
	// ProxyTrust resolves the real client IP for the per-IP auth limiter when
	// behind a trusted reverse proxy. nil = RemoteAddr only.
	ProxyTrust *ratelimit.ProxyTrust
	Registry   prometheus.Registerer
	// Metrics carries the business counters. nil is a no-op (unit tests).
	Metrics   *observability.Metrics
	Config    Config
	Bootstrap *Bootstrap
	Mailer    mailer.Mailer
	// Fleet is the manager the control panel reads allocations from and
	// invokes manual Allocate/Deallocate against. nil when no backend is
	// configured — fleet pages render "not configured" in that case.
	Fleet *fleet.Manager
	// RBAC is the Casbin authorizer. nil preserves the legacy control panel
	// checks for tests and during partial construction.
	RBAC *rbac.Authorizer
	// PluginInfo returns a snapshot of the running fleet plugin (if the
	// backend is a plugin). nil when not a plugin backend; the admin
	// plugins page renders "no plugin backend" in that case.
	PluginInfo func() *PluginSnapshot
	// OperatorRelease releases, for a platform admin, a server that no
	// backend of this server can stop. nil = the page says it is off.
	OperatorRelease *fleet.OperatorRelease
	// TwoFactor encrypts TOTP secrets and signs the 2FA pending cookie.
	// nil = 2FA enrollment unavailable; already-enrolled logins fail closed.
	TwoFactor *twofactor.Cipher
	// CredentialCipher seals stored tenant/project credentials (e.g. the Steam
	// Web API key) at rest. nil = values are stored unsealed (unit tests).
	CredentialCipher *secretseal.Cipher
	// VerifySigningKey signs short-lived email-verification cookies. Startup
	// supplies the same key to the control panel and player site.
	VerifySigningKey []byte
	// CSRFKey is the HMAC key of the CSRF token of a session (LoadCSRFKey).
	// Each host must have the same key.
	CSRFKey []byte
	// StorageLimits (may be nil) reads/writes per-tenant/project storage-size
	// overrides for the rate-limits page.
	StorageLimits storagelimit.LimitStore
	// BillingHandoffKey signs the short-lived upgrade handoff tokens appended
	// to Config.BillingUpgradeURL. nil = no upgrade link renders.
	BillingHandoffKey []byte
	// EnqueuePasswordReset inserts the durable forgot-password delivery job.
	// nil = no job queue; the handler falls back to in-process delivery.
	EnqueuePasswordReset func(ctx context.Context, email string) error
	// Turnstile checks the human-check token on request-access,
	// forgot-password and login. nil = off.
	Turnstile *turnstile.Verifier
}

// PluginSnapshot is the read-only view the admin/plugins page renders.
// Lives here so control panel does not need to import internal/fleet/plugin.
type PluginSnapshot struct {
	Name              string
	Version           string
	ProtocolVersion   int
	Pid               int
	RestartCount      int
	TotalRestartCount int
	HealthErr         string
}

// Handler owns control panel HTTP routes.
type Handler struct {
	pool             *db.Pool
	tenantWrites     *db.TxLimit
	userWrites       *db.TxLimit
	cache            cache.Store
	keyCache         *tenant.KeyCache
	epochCache       *playerauth.CachedEpochValidator
	tokenCache       *managementtoken.Cache
	originsChanged   func()
	limiter          ratelimit.Limiter
	overrides        ratelimit.OverrideStore
	connectionEnvMax int64
	inviteThrottle   *ratelimit.InviteThrottle
	playerInvites    *projectadmin.PlayerInviter
	reg              prometheus.Registerer
	cfg              Config
	bootstrap        *Bootstrap
	mailer           mailer.Mailer
	fleet            *fleet.Manager
	rbac             *rbac.Authorizer
	pluginInfo       func() *PluginSnapshot
	operatorRelease  *fleet.OperatorRelease
	now              func() time.Time
	proxyTrust       *ratelimit.ProxyTrust
	metrics          *observability.Metrics
	// verifySigningKey signs the short-lived verify-pending cookie and is shared
	// across processes and the player site.
	verifySigningKey     []byte
	csrfKey              []byte
	twoFactor            *twofactor.Cipher
	credentialCipher     *secretseal.Cipher
	storageLimits        storagelimit.LimitStore
	billingHandoffKey    []byte
	enqueuePasswordReset func(ctx context.Context, email string) error
	sso                  *sso.Flow
	turnstile            *turnstile.Verifier
}

// New builds the control panel router. Callers should only mount it when
// d.Config.Enabled returns true.
func New(d Deps) http.Handler {
	h := newHandler(d)

	r := chi.NewRouter()
	r.Use(webutil.SecurityHeadersWithFormActions(h.sso.Origins()...))
	r.Use(webutil.CrossOriginProtection(d.Config.BaseURL))
	r.Get("/assets/*", h.assetHandler)
	r.Get("/setup", h.setupTokenPage)
	humanCheck := webutil.AllowTurnstile(d.Turnstile.Key() != "")
	r.With(humanCheck).Get("/login", h.loginPage)
	r.With(humanCheck).Get("/forgot-password", h.forgotPasswordPage)
	r.Get("/reset-password", h.resetPasswordPage)
	r.Get("/login/2fa", h.twoFactorChallengePage)
	r.Get("/verify", h.verifyPage)
	// The per-IP auth bucket covers only requests that carry a credential,
	// code or token. Page GETs above do not spend from it.
	r.Group(func(r chi.Router) {
		if d.Limiter != nil {
			r.Use(ratelimit.NewIPLimiter(d.Limiter, ratelimit.AuthIPRate, ratelimit.AuthIPBurst, d.ProxyTrust, d.Registry))
		}
		r.Post("/login/sso/{provider}/start", h.ssoLoginStart)
		r.Get("/sso/{provider}/callback", h.ssoCallback)
		r.Post("/setup/token", h.verifySetupToken)
		r.Post("/setup", h.completeSetup)
		r.With(humanCheck).Post("/login", h.login)
		r.With(humanCheck).Post("/forgot-password", h.forgotPasswordHandler)
		r.Post("/reset-password", h.resetPasswordHandler)
		r.Post("/login/2fa", h.twoFactorChallenge)
		r.Post("/verify", h.verifyHandler)
		r.Post("/verify/resend", h.verifyResendHandler)
	})

	r.Group(func(r chi.Router) {
		r.Use(h.requireSession)
		r.Use(h.requireCSRF)
		r.Use(h.guardWrites)
		r.Get("/", h.home)
		r.Get("/help", h.helpPage)
		// Tenant creation is platform-admin only; everyone else gets tenants
		// via team invites or the approved public-signup flow.
		r.Group(func(r chi.Router) {
			r.Use(h.requirePlatformAdmin)
			r.Get("/tenants/new", h.newTenantPage)
			r.Post("/tenants", h.createTenantHandler)
		})
		r.Get("/tenants", h.openTenant)
		r.Get("/account/password", h.accountPage)
		// These check the current password or a 2FA code, so a stolen
		// session cannot guess the password without limit.
		r.Group(func(r chi.Router) {
			if d.Limiter != nil {
				r.Use(ratelimit.NewIPLimiter(d.Limiter, ratelimit.AuthIPRate, ratelimit.AuthIPBurst, d.ProxyTrust, d.Registry))
			}
			r.Post("/account/sso/{provider}/link", h.ssoLinkStart)
			r.Post("/account/sso/{provider}/unlink", h.ssoUnlink)
			r.Post("/account/password", h.updatePassword)
			r.Post("/account/2fa/setup", h.twoFactorSetup)
			r.Post("/account/2fa/confirm", h.twoFactorConfirm)
			r.Post("/account/2fa/disable", h.twoFactorDisable)
			r.Post("/account/2fa/backup-codes", h.twoFactorRegenerateBackupCodes)
		})
		r.Route("/tenants/{tenantID}", func(r chi.Router) {
			r.Use(h.requireTenantAccess(roleAdmin))
			r.Use(h.loadPageScope)
			r.Get("/projects", h.projectsPage)
			r.Get("/projects/new", h.newProjectPage)
			r.Post("/projects", h.createProjectHandler)
			r.Get(segAPIKeys, h.apiKeys)
			r.Get("/api-keys/new", h.newAPIKeyPage)
			r.Post(segAPIKeys, h.createAPIKeyHandler)
			r.Get("/api-keys/{apiKeyID}/features", h.apiKeyFeaturesDialog)
			r.Post("/api-keys/{apiKeyID}/label", h.updateAPIKeyLabelHandler)
			r.Post("/api-keys/{apiKeyID}/features", h.updateAPIKeyFeaturesHandler)
			r.Post("/api-keys/{apiKeyID}/revoke", h.revokeAPIKeyHandler)
			r.Get("/rate-limits", h.rateLimitsPage)
			r.Post("/rate-limits/connections", h.updateTenantConnectionLimitHandler)
			r.Post("/rate-limits/api", h.updateTenantAPILimitHandler)
			r.Post("/rate-limits/invites/recipient", h.updateTenantRecipientInviteLimitHandler)
			r.Post("/rate-limits/projects/{projectID}/invites", h.updateProjectInviteLimitHandler)
			r.Post("/rate-limits/storage", h.updateTenantStorageLimitHandler)
			r.Post("/rate-limits/projects/{projectID}/storage", h.updateProjectStorageLimitHandler)
			r.Post("/rate-limits/quotas", h.updateQuotaOverrideHandler)
			r.Get("/team", h.teamPage)
			r.Get(segTeamInvite, h.inviteTeamPage)
			r.Post(segTeamInvite, h.inviteTeammateHandler)
			r.Post("/team/invites/{inviteID}/revoke", h.revokeInviteHandler)
			r.Post("/team/members/{userID}/roles", h.updateMemberRoleHandler)
			r.Post("/team/members/{membershipID}/remove", h.removeMemberHandler)
			r.Get("/projects/{projectID}/players", h.playersListPage)
			r.Get("/projects/{projectID}/players/bans", h.bansPage)
			r.Post("/projects/{projectID}/players/bans/lift", h.liftBanHandler)
			r.Get("/projects/{projectID}/players/{playerID}", h.playerDetailPage)
			r.Post("/projects/{projectID}/players/{playerID}/disable", h.playerToggleDisableHandler)
			r.Post("/projects/{projectID}/players/{playerID}/ban", h.playerToggleBanHandler)
			r.Post("/projects/{projectID}/players/{playerID}/request-delete", h.playerRequestDeleteHandler)
			r.Post("/projects/{projectID}/players/{playerID}/cancel-delete", h.playerCancelDeleteHandler)
			r.Get("/projects/{projectID}/players/invite", h.invitePlayerPage)
			r.Post("/projects/{projectID}/players/invite", h.invitePlayerHandler)
			r.Get("/projects/{projectID}/players/{playerID}/link", h.linkPlayerDialog)
			r.Post("/projects/{projectID}/players/{playerID}/link", h.linkPlayerHandler)
			// Leaderboard CRUD. Always-on (no feature gate); mutations are
			// gated per-handler on project:*:leaderboard, manage.
			r.Get("/projects/{projectID}/leaderboards", h.leaderboardsListPage)
			r.Get("/projects/{projectID}/leaderboards/new", h.leaderboardsNewPage)
			r.Post("/projects/{projectID}/leaderboards", h.leaderboardsCreateHandler)
			r.Get("/projects/{projectID}/leaderboards/{leaderboardID}", h.leaderboardsEditPage)
			r.Post("/projects/{projectID}/leaderboards/{leaderboardID}", h.leaderboardsUpdateHandler)
			r.Post("/projects/{projectID}/leaderboards/{leaderboardID}/delete", h.leaderboardsDeleteHandler)
			r.Post("/projects/{projectID}/leaderboards/{leaderboardID}/restore", h.leaderboardRestoreHandler)
			r.Post("/projects/{projectID}/leaderboards/{leaderboardID}/rollback", h.leaderboardRollbackHandler)
			// Consolidated settings pages (writes reuse the handlers above).
			r.Get("/settings", h.tenantSettingsPage(settingsTabGeneral))
			r.Get("/settings/custom-token", h.tenantSettingsPage(settingsTabCustomToken))
			r.Get("/settings/plan", h.tenantSettingsPage(settingsTabPlan))
			r.Post("/settings/tier", h.updateTenantTierHandler)
			r.Post("/settings/features", h.updateTenantFeatureHandler)
			r.Post("/settings/change-requests", h.submitChangeRequestHandler)
			r.Post("/settings/disable", h.disableTenantHandler)
			r.Post("/settings/custom-token", h.updateCustomTokenKeyHandler)
			r.Post("/settings/enable", h.enableTenantHandler)
			r.Get("/projects/{projectID}/settings", h.projectSettingsPage(settingsTabGeneral))
			r.Get("/projects/{projectID}/settings/remote-config", h.projectSettingsPage(settingsTabRemoteConfig))
			r.Get("/projects/{projectID}/settings/browser-origins", h.projectSettingsPage(settingsTabOrigins))
			r.Get("/projects/{projectID}/settings/steam", h.projectSettingsPage(settingsTabSteam))
			r.Post("/projects/{projectID}/config", h.updateRemoteConfigHandler)
			r.Post("/projects/{projectID}/config/rollback", h.remoteConfigRollbackHandler)
			r.Post("/projects/{projectID}/allowed-origins", h.updateAllowedOriginsHandler)
			r.Post("/projects/{projectID}/steam-auth", h.updateSteamAuthHandler)
			// Management tokens. FEATURE_MANAGEMENT_API_ENABLED off hides
			// these routes (404).
			r.Group(func(r chi.Router) {
				r.Use(h.requireManagementFeature)
				r.Get("/projects/{projectID}/management-tokens", h.managementTokensPage)
				r.Post("/projects/{projectID}/management-tokens", h.managementTokenCreateHandler)
				r.Post("/projects/{projectID}/management-tokens/{tokenID}/revoke", h.managementTokenRevokeHandler)
			})
			// Dedicated-server fleet surface (fleets, allocations, and the
			// matchmaker queue that feeds them). The FEATURE_FLEET_ENABLED kill
			// switch hides these routes entirely (404) when off, so operators
			// can't configure a feature the process refuses to run.
			r.Group(func(r chi.Router) {
				r.Use(h.requireFleetFeature)
				// Read-only views require the per-object read capability
				// (project:*:matchmaker / :allocation / :fleet). tenant_admin
				// has matchmaker read only; it lacks allocation and fleet read.
				// Mutations keep their own stronger checks
				// in-handler and stay outside the read gate because in this
				// RBAC `manage` does not imply `read`.
				r.Group(func(r chi.Router) {
					r.Use(h.requireProjectRead(rbac.ProjectMatchmakerObject))
					r.Get("/projects/{projectID}/matchmaker", h.matchmakerQueuePage)
					r.Get("/projects/{projectID}/matchmaker/table", h.matchmakerQueueFragment)
				})
				r.Group(func(r chi.Router) {
					r.Use(h.requireProjectRead(rbac.ProjectAllocationObject))
					r.Get("/projects/{projectID}/allocations", h.allocationsListPage)
					r.Get("/projects/{projectID}/allocations/table", h.allocationsListFragment)
					r.Get("/projects/{projectID}/allocations/new", h.allocationsNewPage)
					r.Get("/projects/{projectID}/allocations/{allocID}", h.allocationsDetailPage)
					r.Get("/projects/{projectID}/allocations/{allocID}/events", h.allocationsDetailFragment)
					r.Get("/projects/{projectID}/allocations/{allocID}/deallocate", h.allocationsDeallocatePage)
				})
				r.Post("/projects/{projectID}/allocations", h.allocationsAllocateHandler)
				r.Post("/projects/{projectID}/allocations/{allocID}/deallocate", h.allocationsDeallocateHandler)
				r.Group(func(r chi.Router) {
					r.Use(h.requireProjectRead(rbac.ProjectFleetObject))
					r.Get("/projects/{projectID}/fleets", h.fleetsListPage)
					r.Get("/projects/{projectID}/fleets/new", h.fleetsNewPage)
					r.Get("/projects/{projectID}/fleets/new/form", h.fleetsNewFormFragment)
					r.Get("/projects/{projectID}/fleets/{fleetID}", h.fleetsEditPage)
				})
				r.Post("/projects/{projectID}/fleets", h.fleetsCreateHandler)
				r.Post("/projects/{projectID}/fleets/{fleetID}", h.fleetsUpdateHandler)
				r.Post("/projects/{projectID}/fleets/{fleetID}/delete", h.fleetsDeleteHandler)
				r.Post("/projects/{projectID}/fleets/{fleetID}/restore", h.fleetsRestoreHandler)
				r.Get("/fleet/backends", h.fleetBackendsPage)
				// Fleet connections: FLEET_PROJECT_PLUGINS empty hides them
				// (404) too. Pages need (fleet_connection, read); each write
				// checks (fleet_connection, manage) and the grants in the
				// handler.
				r.Group(func(r chi.Router) {
					r.Use(h.requireConnectionsSwitch)
					r.Group(func(r chi.Router) {
						r.Use(h.requireProjectRead(rbac.ProjectFleetConnectionObject))
						r.Get("/projects/{projectID}/fleets/connections", h.connectionsListPage)
						r.Get("/projects/{projectID}/fleets/connections/new", h.connectionsNewPage)
						r.Get("/projects/{projectID}/fleets/connections/new/form", h.connectionsNewFormFragment)
						r.Get("/projects/{projectID}/fleets/connections/{connectionID}", h.connectionDetailPage)
					})
					r.Post("/projects/{projectID}/fleets/connections", h.connectionCreateHandler)
					r.Post("/projects/{projectID}/fleets/connections/test", h.connectionTestValuesHandler)
					r.Post("/projects/{projectID}/fleets/connections/{connectionID}/test-values", h.connectionTestChangeHandler)
					r.Post("/projects/{projectID}/fleets/connections/{connectionID}", h.connectionUpdateHandler)
					r.Post("/projects/{projectID}/fleets/connections/{connectionID}/test", h.connectionTestHandler)
					r.Post("/projects/{projectID}/fleets/connections/{connectionID}/delete", h.connectionDeleteHandler)
				})
			})
		})
		r.Route("/admin", func(r chi.Router) {
			r.Use(h.requirePlatformAdmin)
			r.Get("/team", h.platformTeamPage)
			r.Get(segTeamInvite, h.invitePlatformAdminPage)
			r.Post(segTeamInvite, h.invitePlatformAdminHandler)
			r.Post("/team/invites/{inviteID}/revoke", h.revokePlatformInviteHandler)
			r.Get("/users", h.platformUsersPage)
			r.Post("/users/{userID}/disable", h.disableControlPanelUserHandler)
			r.Post("/users/{userID}/enable", h.enableControlPanelUserHandler)
			r.Get("/tenant-signups", h.tenantSignupRequestsPage)
			r.Post("/tenant-signups/config", h.setPublicSignupEnabledHandler)
			r.Post("/tenant-signups/{id}/approve", h.approveTenantSignupHandler)
			r.Post("/tenant-signups/{id}/deny", h.denyTenantSignupHandler)
			r.Get("/change-requests", h.changeRequestsPage)
			r.Post("/change-requests/{id}/approve", h.approveChangeRequestHandler)
			r.Post("/change-requests/{id}/deny", h.denyChangeRequestHandler)
			r.Get("/player-accounts", h.platformPlayerAccountsPage)
			r.Get("/player-accounts/{accountID}", h.platformPlayerAccountDetailPage)
			r.Post("/player-accounts/{accountID}/disable", h.disablePlayerAccountHandler)
			r.Post("/player-accounts/{accountID}/enable", h.enablePlayerAccountHandler)
			r.Get("/plugins", h.platformPluginsPage)
			r.Get("/fleet-release", h.operatorReleasePage)
			r.Post("/fleet-release/tenants/{tenantID}/allocations/{allocationID}", h.operatorReleaseHandler)
			r.Get("/settings", h.serverSettingsPage)
		})
		r.Post("/logout", h.logout)
	})

	// Invite acceptance is reachable without a session — the magic link
	// IS the session bootstrap. The control panel's session-bound CSRF
	// middleware doesn't apply here; instead we use the double-submit
	// cookie helper so the POST handler can still verify intent.
	r.Group(func(r chi.Router) {
		r.Use(webutil.CSRFCookie(webutil.CSRFConfig{
			Path:     pathControlPanel,
			Secure:   h.cfg.CookieSecure,
			SameSite: http.SameSiteLaxMode,
		}))
		r.Use(webutil.RequireCSRF)
		r.Get("/invite/accept", h.acceptInvitePage)
		// The POST checks the magic-link code and sets a password, and the
		// provider round trip is new public work, so both sit behind the
		// per-IP cap like the login routes.
		r.Group(func(r chi.Router) {
			if d.Limiter != nil {
				r.Use(ratelimit.NewIPLimiter(d.Limiter, ratelimit.AuthIPRate, ratelimit.AuthIPBurst, d.ProxyTrust, d.Registry))
			}
			r.Post("/invite/accept", h.acceptInviteHandler)
			r.Post("/invite/accept/sso/{provider}/start", h.ssoInviteStart)
		})
	})

	// Public tenant sign-up: unauthenticated request form + approved-invite
	// acceptance. The submits are rate-limited by IP (they are public) and
	// CSRF-guarded via the same double-submit cookie as invite acceptance.
	r.Group(func(r chi.Router) {
		r.Use(webutil.CSRFCookie(webutil.CSRFConfig{
			Path:     pathControlPanel,
			Secure:   h.cfg.CookieSecure,
			SameSite: http.SameSiteLaxMode,
		}))
		r.Use(webutil.RequireCSRF)
		r.With(humanCheck).Get("/request-access", h.tenantSignupPage)
		r.Get("/request-access/accept", h.tenantSignupAcceptPage)
		r.Group(func(r chi.Router) {
			if d.Limiter != nil {
				r.Use(ratelimit.NewIPLimiter(d.Limiter, ratelimit.AuthIPRate, ratelimit.AuthIPBurst, d.ProxyTrust, d.Registry))
			}
			r.With(humanCheck).Post("/request-access", h.tenantSignupHandler)
			r.Post("/request-access/accept", h.tenantSignupAcceptHandler)
			r.Post("/request-access/accept/sso/{provider}/start", h.ssoSignupAcceptStart)
		})
	})

	return r
}

func newHandler(d Deps) *Handler {
	if len(d.VerifySigningKey) != verifycode.SigningKeySize {
		panic(fmt.Sprintf("control panel: email verify signing key has %d bytes, want %d", len(d.VerifySigningKey), verifycode.SigningKeySize))
	}
	if len(d.CSRFKey) != CSRFKeySize {
		panic(fmt.Sprintf("control panel: csrf key has %d bytes, want %d", len(d.CSRFKey), CSRFKeySize))
	}
	bootstrap := d.Bootstrap
	if bootstrap == nil {
		bootstrap = DisabledBootstrap()
	}
	h := &Handler{
		pool:                 d.Pool,
		tenantWrites:         d.TenantWrites,
		userWrites:           db.NewTxLimit(1),
		cache:                d.Cache,
		keyCache:             d.APIKeyCache,
		epochCache:           d.SessionEpochCache,
		tokenCache:           d.ManagementTokenCache,
		originsChanged:       d.OriginsChanged,
		limiter:              d.Limiter,
		overrides:            d.RateLimitOverrides,
		connectionEnvMax:     d.ConnectionEnvMax,
		reg:                  d.Registry,
		cfg:                  d.Config,
		bootstrap:            bootstrap,
		mailer:               d.Mailer,
		fleet:                d.Fleet,
		rbac:                 d.RBAC,
		pluginInfo:           d.PluginInfo,
		operatorRelease:      d.OperatorRelease,
		now:                  time.Now,
		proxyTrust:           d.ProxyTrust,
		metrics:              d.Metrics,
		verifySigningKey:     append([]byte(nil), d.VerifySigningKey...),
		csrfKey:              append([]byte(nil), d.CSRFKey...),
		twoFactor:            d.TwoFactor,
		credentialCipher:     d.CredentialCipher,
		storageLimits:        d.StorageLimits,
		billingHandoffKey:    append([]byte(nil), d.BillingHandoffKey...),
		enqueuePasswordReset: d.EnqueuePasswordReset,
		turnstile:            d.Turnstile,
	}
	h.sso = newSSOFlow(h, d.Config.SSOProviders)
	if d.Limiter != nil && d.Registry != nil {
		h.inviteThrottle = ratelimit.NewInviteThrottle(d.Limiter, ratelimit.DefaultInviteLimits, d.Registry).
			WithOverrides(d.RateLimitOverrides)
	}
	h.playerInvites = &projectadmin.PlayerInviter{
		Pool: d.Pool, Throttle: h.inviteThrottle, Mailer: d.Mailer, MailFrom: d.Config.MailFrom,
		BaseURL: d.Config.BaseURL, SigningKey: h.verifySigningKey, Metrics: d.Metrics,
	}
	return h
}

func (h *Handler) assetHandler(w http.ResponseWriter, r *http.Request) {
	webassets.Serve(w, r, staticFS, "static", controlPanelAssetVersions)
}

func (h *Handler) home(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	tenants, err := h.listTenants(r.Context(), session.User)
	if err != nil {
		http.Error(w, "Account Tenant list failed", http.StatusInternalServerError)
		return
	}
	webutil.Render(r, w, HomePage(HomeView{
		UserEmail:       session.User.Email,
		CSRFToken:       session.CSRFToken,
		Tenants:         tenants,
		IsPlatformAdmin: session.User.IsPlatformAdmin,
	}))

}

func (h *Handler) helpPage(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, HelpPage(HelpView{UserEmail: session.User.Email, CSRFToken: session.CSRFToken}))
}

func (h *Handler) newTenantPage(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	// The tenant create result, with its key, is swapped into this page.
	webutil.NoStore(w)
	webutil.Render(r, w, NewTenantPage(NewTenantView{UserEmail: session.User.Email, CSRFToken: session.CSRFToken}))
}

func (h *Handler) projectsPage(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	projects, err := h.listProjects(r.Context(), tenantID)
	if err != nil {
		http.Error(w, msgProjectListFailed, http.StatusInternalServerError)
		return
	}
	session, _ := sessionFromContext(r.Context())
	fleetRead, allocationRead := h.projectFleetReads(r.Context(), tenantID, projects)
	webutil.Render(r, w, ProjectsPage(ProjectsView{
		UserEmail:      session.User.Email,
		TenantID:       tenantID,
		CSRFToken:      session.CSRFToken,
		Projects:       projects,
		Message:        flashMessage(r),
		FleetRead:      fleetRead,
		AllocationRead: allocationRead,
	}))

}

func (h *Handler) newProjectPage(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, NewProjectPage(NewProjectView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
		TenantID:  tenantID,
	}))

}

func (h *Handler) createProjectHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	name := r.Form.Get("name")
	session, _ := sessionFromContext(r.Context())
	_, err := h.createProject(r.Context(), session.User.ID, tenantID, name)
	if err != nil {
		view := NewProjectView{
			UserEmail: session.User.Email,
			CSRFToken: session.CSRFToken,
			TenantID:  tenantID,
			Name:      name,
			Error:     "Game Project creation failed",
		}
		status := http.StatusInternalServerError
		var qe *quota.ErrQuotaExceeded
		switch {
		case errors.Is(err, errInvalidProjectName):
			status = http.StatusUnprocessableEntity
			view.Error = ""
			view.FieldErrors = map[string]string{"name": "Game Project name is required"}
		case errors.Is(err, errDuplicateProject):
			status = http.StatusConflict
			view.Error = ""
			view.FieldErrors = map[string]string{"name": "A Game Project with that name already exists"}
		case errors.As(err, &qe):
			status = http.StatusConflict
			view.Error = fmt.Sprintf("You've reached your plan's Game Project limit (%d). "+
				"Request a tier upgrade from Account Tenant settings to add more.", qe.Limit)
		}
		webutil.RenderStatus(r, w, status, NewProjectPage(view))
		return
	}
	redirectFlash(w, r, pathTenantsPrefix+strconv.FormatInt(tenantID, 10)+"/projects", flashProjectCreated)
}

func (h *Handler) createTenantHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "HX-Request")
	if !webutil.ParseForm(w, r) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	result, err := h.createTenant(r.Context(), signupInput{
		ActorUserID: session.User.ID,
		TenantName:  r.Form.Get("tenant_name"),
		ProjectName: r.Form.Get("project_name"),
		KeyLabel:    r.Form.Get("label"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		msg := "Account Tenant creation failed"
		switch {
		case errors.Is(err, errInvalidSignup):
			status = http.StatusUnprocessableEntity
			msg = "Account Tenant name and Game Project name are required"
		case errors.Is(err, projectadmin.ErrInvalidKeyLabel):
			status = http.StatusUnprocessableEntity
			msg = err.Error()
		case errors.Is(err, errDuplicateTenantName):
			status = http.StatusConflict
			msg = "An Account Tenant with that name already exists"
		}
		webutil.RenderStatus(r, w, status, FormErrorFragment(msg))
		return
	}
	webutil.NoStore(w)
	webutil.Render(r, w, SignupSuccessPage(SignupSuccessView(result)))
}

func (h *Handler) openTenant(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("tenant_id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if raw == "" || err != nil || id <= 0 {
		http.Redirect(w, r, pathControlPanel, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, pathTenantsPrefix+strconv.FormatInt(id, 10)+segAPIKeys, http.StatusSeeOther)
}

func (h *Handler) apiKeys(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	keys, err := h.listAPIKeys(r.Context(), tenantID)
	if err != nil {
		http.Error(w, "api key list failed", http.StatusInternalServerError)
		return
	}
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, APIKeysPage(APIKeysView{
		UserEmail: session.User.Email,
		TenantID:  tenantID,
		CSRFToken: session.CSRFToken,
		Keys:      keys,
	}))

}

func (h *Handler) apiKeyFeaturesDialog(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	apiKeyID, ok := parsePathID(w, r, "apiKeyID")
	if !ok {
		return
	}
	keys, err := h.listAPIKeys(r.Context(), tenantID)
	if err != nil {
		http.Error(w, "api key load failed", http.StatusInternalServerError)
		return
	}
	for _, key := range keys {
		if key.ID == apiKeyID {
			session, _ := sessionFromContext(r.Context())
			webutil.Render(r, w, APIKeyFeaturesDialog(tenantID, session.CSRFToken, key))
			return
		}
	}
	http.NotFound(w, r)
}

func (h *Handler) newAPIKeyPage(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	projects, err := h.listProjects(r.Context(), tenantID)
	if err != nil {
		http.Error(w, msgProjectListFailed, http.StatusInternalServerError)
		return
	}
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, NewAPIKeyPage(NewAPIKeyView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
		TenantID:  tenantID,
		Projects:  projects,
		// Default to publishable: the safer choice for someone who isn't
		// sure. A secret key embedded in a shipped client is the kind of
		// thing that ends up on a public CDN.
		KeyType: string(tenant.KeyTypePublishable),
	}))

}

func (h *Handler) createAPIKeyHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	rawProjectID := r.Form.Get("project_id")
	label := r.Form.Get("label")
	rawKeyType := r.Form.Get("key_type")
	keyType := tenant.KeyType(rawKeyType)
	if keyType != tenant.KeyTypePublishable && keyType != tenant.KeyTypeSecret {
		h.renderNewAPIKeyError(w, r, tenantID, label, rawProjectID, rawKeyType,
			http.StatusUnprocessableEntity,
			map[string]string{"key_type": "Pick a key type"}, "")
		return
	}
	// The shared roleAdmin route guard only checks project:manage, so enforce
	// the key-type capability here (api_key:secret vs api_key:publishable) —
	// roles without the matching grant (e.g. analyst) are denied.
	keyObject, _ := projectadmin.APIKeyObject(string(keyType))
	if !h.requireControlPanelPermission(w, r, tenantID, keyObject, rbac.ActionManage) {
		return
	}
	var projectID *int64
	if rawProjectID != "" {
		id, err := strconv.ParseInt(rawProjectID, 10, 64)
		if err != nil || id <= 0 {
			h.renderNewAPIKeyError(w, r, tenantID, label, rawProjectID, rawKeyType,
				http.StatusUnprocessableEntity,
				map[string]string{"project_id": "Pick a valid Game Project (or leave empty for all Game Projects in the Account Tenant)"}, "")
			return
		}
		projectID = &id
	}
	result, err := h.createAPIKey(r.Context(), session.User.ID, createKeyInput{
		TenantID:  tenantID,
		ProjectID: projectID,
		Label:     label,
		KeyType:   keyType,
	})
	if err != nil {
		if errors.Is(err, projectadmin.ErrInvalidKeyLabel) {
			h.renderNewAPIKeyError(w, r, tenantID, label, rawProjectID, rawKeyType,
				http.StatusUnprocessableEntity, map[string]string{"label": err.Error()}, "")
			return
		}
		if errors.Is(err, errProjectNotInTenant) {
			h.renderNewAPIKeyError(w, r, tenantID, label, rawProjectID, rawKeyType,
				http.StatusUnprocessableEntity,
				map[string]string{"project_id": "Pick a valid Game Project (or leave empty for all Game Projects in the Account Tenant)"}, "")
			return
		}
		h.renderNewAPIKeyError(w, r, tenantID, label, rawProjectID, rawKeyType,
			http.StatusInternalServerError, nil, "api key create failed")
		return
	}
	webutil.NoStore(w)
	webutil.Render(r, w, APIKeyCreatedPage(SignupSuccessView{
		TenantID: tenantID,
		APIKeyID: result.APIKeyID,
		APIKey:   result.APIKey,
	}, session.User.Email, session.CSRFToken))

}

// renderNewAPIKeyError re-renders the new API key page with field errors
// and the form values the user already typed.
func (h *Handler) renderNewAPIKeyError(w http.ResponseWriter, r *http.Request, tenantID int64, label, projectID, keyType string, status int, fieldErrors map[string]string, errorMsg string) {
	session, _ := sessionFromContext(r.Context())
	projects, err := h.listProjects(r.Context(), tenantID)
	if err != nil {
		http.Error(w, msgProjectListFailed, http.StatusInternalServerError)
		return
	}
	if keyType == "" {
		keyType = string(tenant.KeyTypePublishable)
	}
	webutil.RenderStatus(r, w, status, NewAPIKeyPage(NewAPIKeyView{
		UserEmail:   session.User.Email,
		CSRFToken:   session.CSRFToken,
		TenantID:    tenantID,
		Projects:    projects,
		Label:       label,
		ProjectID:   projectID,
		KeyType:     keyType,
		Error:       errorMsg,
		FieldErrors: fieldErrors,
	}))

}

func (h *Handler) updateAPIKeyLabelHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, apiKeyID, ok := parseTenantAndAPIKeyIDs(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	switch err := h.updateAPIKeyLabel(r.Context(), session.User.ID, tenantID, apiKeyID, r.Form.Get("label")); {
	case err == nil:
		htmxRedirect(w, r, pathTenantsPrefix+strconv.FormatInt(tenantID, 10)+segAPIKeys)
	case errors.Is(err, projectadmin.ErrAPIKeyManageDenied):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, projectadmin.ErrAPIKeyNotFound):
		http.Error(w, "api key not found", http.StatusNotFound)
	case errors.Is(err, projectadmin.ErrInvalidKeyLabel):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	default:
		http.Error(w, "api key label failed", http.StatusInternalServerError)
	}
}

func (h *Handler) updateAPIKeyFeaturesHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, apiKeyID, ok := parseTenantAndAPIKeyIDs(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	scopes, err := parseManagedAPIKeyScopes(r.Form)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	session, _ := sessionFromContext(r.Context())
	switch err := h.updateAPIKeyManagedScopes(r.Context(), session.User.ID, tenantID, apiKeyID, scopes); {
	case err == nil:
		htmxRedirect(w, r, pathTenantsPrefix+strconv.FormatInt(tenantID, 10)+segAPIKeys)
	case errors.Is(err, projectadmin.ErrInvalidKeyScope), errors.Is(err, projectadmin.ErrScopeNotGrantable), errors.Is(err, projectadmin.ErrAPIKeyManageDenied):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, projectadmin.ErrAPIKeyNotFound):
		http.Error(w, "api key not found", http.StatusNotFound)
	default:
		http.Error(w, "api key feature update failed", http.StatusInternalServerError)
	}
}

func (h *Handler) revokeAPIKeyHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, apiKeyID, ok := parseTenantAndAPIKeyIDs(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	switch err := h.revokeAPIKey(r.Context(), session.User.ID, tenantID, apiKeyID); {
	case err == nil:
		htmxRedirect(w, r, pathTenantsPrefix+strconv.FormatInt(tenantID, 10)+segAPIKeys)
	case errors.Is(err, projectadmin.ErrAPIKeyManageDenied):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, projectadmin.ErrAPIKeyNotFound):
		http.Error(w, "api key not found", http.StatusNotFound)
	default:
		http.Error(w, "api key revoke failed", http.StatusInternalServerError)
	}
}

func (h *Handler) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, err := h.sessionFromRequest(r)
		if errors.Is(err, errInvalidSession) {
			http.Redirect(w, r, pathControlPanelLogin, http.StatusSeeOther)
			return
		}
		if err != nil {
			webutil.InternalError(w, "control panel session", err)
			return
		}
		next.ServeHTTP(w, r.WithContext(h.sessionContext(r.Context(), session)))
	})
}

func (h *Handler) requirePlatformAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := sessionFromContext(r.Context())
		if !ok {
			http.Error(w, "missing session", http.StatusUnauthorized)
			return
		}
		if !session.User.IsPlatformAdmin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) requireTenantAccess(minRole string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantID, ok := parsePathID(w, r, "tenantID")
			if !ok {
				return
			}
			session, ok := sessionFromContext(r.Context())
			if !ok {
				http.Error(w, "missing session", http.StatusUnauthorized)
				return
			}
			if h.rbac == nil {
				http.Error(w, "authorization unavailable", http.StatusInternalServerError)
				return
			}
			obj, act := tenantAccessPermission(minRole)
			allowed, err := h.rbac.CanControlPanel(session.User.ID, tenantID, obj, act)
			if err != nil {
				http.Error(w, "Account Tenant access check failed", http.StatusInternalServerError)
				return
			}
			if !allowed {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			// A platform-disabled tenant locks its own admins out; a
			// self-disabled tenant keeps control-panel access so its admins
			// can re-enable or export.
			if !session.User.IsPlatformAdmin {
				locked, lerr := h.tenantPlatformDisabled(r.Context(), tenantID)
				if lerr != nil {
					http.Error(w, "Account Tenant access check failed", http.StatusInternalServerError)
					return
				}
				if locked {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
			}
			next.ServeHTTP(w, guardTenantWrites(r, session.User, tenantID, minRole))
		})
	}
}

func tenantAccessPermission(minRole string) (string, string) {
	switch minRole {
	case roleOwner:
		return rbac.ObjectTenant, rbac.ActionManage
	case roleAdmin:
		return rbac.ObjectProject, rbac.ActionManage
	default:
		return rbac.ObjectProject, rbac.ActionRead
	}
}

// htmxRedirect sends an HX-Redirect header for HTMX clients (which would
// otherwise transparently follow a 303 into the swap target) and a plain
// 303 See Other for everything else.
func htmxRedirect(w http.ResponseWriter, r *http.Request, path string) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", path)
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, path, http.StatusSeeOther) //nolint:gosec // each caller builds path from a constant prefix, parsed IDs, and a fixed flash code
}

func parseTenantAndAPIKeyIDs(w http.ResponseWriter, r *http.Request) (int64, int64, bool) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return 0, 0, false
	}
	apiKeyID, ok := parsePathID(w, r, "apiKeyID")
	if !ok {
		return 0, 0, false
	}
	return tenantID, apiKeyID, true
}

func parsePathID(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

// clientIP extracts the audit IP, delegating to the shared ProxyTrust resolver
// so audit rows and the per-IP limiter agree on the real client. Forwarded
// headers are honored only when the TCP peer is a configured trusted proxy.
func (h *Handler) clientIP(r *http.Request) string {
	return h.proxyTrust.ClientIP(r)
}
