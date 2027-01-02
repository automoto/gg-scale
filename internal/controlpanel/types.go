// Package control panel implements the M1 server-rendered admin control panel.
package controlpanel

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/sso"
)

// Config controls control panel mounting and cookie behavior.
type Config struct {
	Mount        bool
	CookieSecure bool
	// BaseURL is the externally-visible origin (scheme + host) prepended
	// to magic links emitted in invite emails. Empty means "use a
	// relative path" — fine for dev but not for production.
	BaseURL string
	// MailFrom is the From: address used by invitation and verification
	// emails. Empty disables emails (a recorder/log-only fallback can
	// still surface the codes through audit logs).
	MailFrom string
	// TrustedProxyHeader is honored for audit IPs only when RemoteAddr is in
	// TrustedProxyCIDRs. Empty disables forwarded-IP trust.
	TrustedProxyHeader string
	TrustedProxyCIDRs  []string
	// FleetEnabled mirrors the FEATURE_FLEET_ENABLED startup switch. When
	// false the control panel hides every dedicated-server fleet surface and its
	// routes 404, so operators can't configure a feature the process refuses
	// to run.
	FleetEnabled bool
	// FleetProjectPlugins mirrors FLEET_PROJECT_PLUGINS: the plugins that a
	// Game Project can connect to its own backend. The fleet connection pages
	// and the fleet_connections grant need FleetEnabled and at least one.
	FleetProjectPlugins []string
	// RelayEnabled mirrors the FEATURE_P2P_RELAY_ENABLED startup switch. Gates
	// whether the p2p_relay per-key scope can be granted from the control panel.
	RelayEnabled bool
	// StorageMaxValueBytes is the platform default storage value cap, shown on
	// the rate-limits page as the fallback when no tenant/project override is set.
	StorageMaxValueBytes int64
	// StorageValueCeilingBytes is the highest value size that an override may
	// allow; 0 uses the compiled fallback (16 MiB).
	StorageValueCeilingBytes int64
	// DeleteGracePeriod is how long a requested player deletion stays
	// cancellable before the purge sweep hard-deletes the data; 0 uses the
	// compiled fallback (30 days).
	DeleteGracePeriod time.Duration
	// SSOProviders are the sign-in providers that are on, by name. Empty
	// means single sign-on is off and no provider button renders.
	SSOProviders map[string]sso.Provider
	// BillingPortalURL mirrors BILLING_PORTAL_URL: the static Stripe Customer
	// Portal link rendered as "Manage billing" on tenant settings. Empty
	// renders nothing (self-host default).
	BillingPortalURL string
	// BillingUpgradeURL mirrors BILLING_UPGRADE_URL: the billing service's
	// /start page rendered as "Upgrade", carrying a signed handoff token.
	// Empty renders nothing.
	BillingUpgradeURL string
	// EnforceNewTenantQuotas mirrors QUOTAS_ENFORCE_NEW_TENANTS. When true,
	// tenant provisioning sets enforce_quotas=true on the new tenant so the
	// class ladder is enforced from creation.
	EnforceNewTenantQuotas bool
	// ManagementAPIEnabled mirrors FEATURE_MANAGEMENT_API_ENABLED. When false
	// the management token page is hidden and its routes 404.
	ManagementAPIEnabled bool
	// ManagementMaxExpiryDays mirrors MANAGEMENT_TOKEN_MAX_EXPIRY_DAYS; 0 uses
	// 365.
	ManagementMaxExpiryDays int
	// ManagementMaxProjectTokens mirrors MANAGEMENT_MAX_PROJECT_TOKENS; 0 uses
	// 20.
	ManagementMaxProjectTokens int
	// CORSMaxProjectOrigins mirrors CORS_MAX_PROJECT_ORIGINS; 0 uses 20.
	CORSMaxProjectOrigins int
	// CORSOriginCacheTTL mirrors CORS_ORIGIN_CACHE_TTL; 0 uses the default.
	CORSOriginCacheTTL time.Duration
	// ServerSettings is the redacted, read-only snapshot of server-wide (env)
	// configuration shown on the platform-admin server settings page. Built in
	// main.go so raw secrets are reduced to booleans before crossing into this
	// package.
	ServerSettings ServerSettingsSnapshot
}

// ServerSettingsSnapshot is the read-only view of server-wide configuration
// rendered on the platform-admin server settings page. Mail, network, and
// secret configuration stay out of it — operators read those from the
// environment, not the panel.
type ServerSettingsSnapshot struct {
	Env      string
	LogLevel string
	HTTPAddr string

	PlayersEnabled              bool
	FeatureFleetEnabled         bool
	FeatureP2PRelayEnabled      bool
	FeatureManagementAPIEnabled bool

	ManagementTokenMaxExpiryDays   int
	ManagementTokenRatePerSecond   int
	ManagementTokenRateBurst       int
	ManagementTokenCacheTTL        time.Duration
	ManagementTokenCacheMaxEntries int
	ManagementMaxProjectTokens     int
	ManagementMaxProjectAPIKeys    int

	CORSAllowedOrigins    []string
	CORSMaxProjectOrigins int

	LeaderboardMaxPerProject int

	FleetBackend string
	FleetRegion  string

	FleetAllocationMaxCapacity        int
	FleetMaxLiveAllocationsPerProject int
	// AgonesProjectIsolation mirrors AGONES_PROJECT_ISOLATION. When it is
	// off and the backend is plugin:agones, the page shows a warning.
	AgonesProjectIsolation bool
}

// Enabled reports whether the control panel should be mounted.
func (c Config) Enabled() bool {
	return c.Mount
}

// LoginView is the data rendered by the control panel login template.
type LoginView struct {
	Email            string
	Error            string
	FieldErrors      map[string]string
	Providers        []SSOProviderView
	TurnstileSiteKey string
}

// SSOProviderView is one enabled sign-in provider, for a button on the auth
// pages or a row in the sign-in methods card.
type SSOProviderView struct {
	Name     string
	Label    string
	Linked   bool
	LinkedAt time.Time
}

// ForgotPasswordView is the data for the forgot-password request page.
type ForgotPasswordView struct {
	// Submitted switches to the constant "If an account matches" confirmation.
	Submitted        bool
	Error            string
	TurnstileSiteKey string
}

// ResetPasswordView is the data for the set-a-new-password form.
type ResetPasswordView struct {
	Token       string
	FieldErrors map[string]string
}

// SetupTokenView is the data rendered by step 1 of first-run setup.
type SetupTokenView struct {
	TokenFilePath string
	Error         string
	FieldErrors   map[string]string
}

// SetupAdminView is the data rendered by step 2 of first-run setup.
type SetupAdminView struct {
	Token       string
	Email       string
	Error       string
	FieldErrors map[string]string
}

// TenantView is one tenant visible to a control panel user.
type TenantView struct {
	ID        int64
	Name      string
	Role      string
	CreatedAt time.Time
}

type navDestination string

const (
	navTenants         navDestination = "tenants"
	navProjects        navDestination = "projects"
	navAPIKeys         navDestination = "api-keys"
	navTeam            navDestination = "team"
	navTenantSettings  navDestination = "tenant-settings"
	navRateLimits      navDestination = "rate-limits"
	navPlayers         navDestination = "players"
	navLeaderboards    navDestination = "leaderboards"
	navFleets          navDestination = "fleets"
	navAllocations     navDestination = "allocations"
	navMatchmaker      navDestination = "matchmaker"
	navProjectSettings navDestination = "project-settings"
	navPlatformUsers   navDestination = "platform-users"
	navTenantSignups   navDestination = "tenant-signups"
	navChangeRequests  navDestination = "change-requests"
	navPlayerAccounts  navDestination = "player-accounts"
	navPlatformTeam    navDestination = "platform-team"
	navServerSettings  navDestination = "server-settings"
	navPlugins         navDestination = "plugins"
	navOperatorRelease navDestination = "operator-release"
	navHelp            navDestination = "help"
	navAccount         navDestination = "account"
)

// AppNav is the compact, context-aware control-panel navigation model used by
// appLayout. Pages pass only the resource context they already know.
type AppNav struct {
	Active          navDestination
	TenantID        int64
	ProjectID       int64
	IsPlatformAdmin bool
	PluginsEnabled  bool
}

// IsActive reports whether dest is the currently active nav destination.
func (n AppNav) IsActive(dest navDestination) bool {
	return n.Active == dest
}

// contextTenantName is the name line of the sidebar's tenant entry. The
// tenant list is the list of all tenants, also when a single-tenant owner is
// scoped to their tenant there.
func (n AppNav) contextTenantName(name string) string {
	if name != "" {
		return name
	}
	if n.TenantID > 0 && !n.IsActive(navTenants) {
		return "Unnamed Account Tenant"
	}
	return "All Account Tenants"
}

// isPlatformAdmin reports whether the Admin nav section renders. The request
// context (set once in requireSession) is the source of truth so the section
// shows on every page; the explicit flag keeps direct renders working.
func (n AppNav) isPlatformAdmin(ctx context.Context) bool {
	return n.IsPlatformAdmin || navFactsFromContext(ctx).IsPlatformAdmin
}

// pluginsEnabled mirrors isPlatformAdmin for the Plugins nav entry.
func (n AppNav) pluginsEnabled(ctx context.Context) bool {
	return n.PluginsEnabled || navFactsFromContext(ctx).PluginsEnabled
}

// HomeView is the data rendered by the control panel landing page.
type HomeView struct {
	UserEmail       string
	CSRFToken       string
	Tenants         []TenantView
	IsPlatformAdmin bool
}

// nav builds the landing-page navigation. A non-platform admin who belongs to
// exactly one tenant is auto-scoped to it so the Menu exposes that tenant's
// pages without a hop through the tenant list first.
func (v HomeView) nav() AppNav {
	n := AppNav{Active: navTenants, IsPlatformAdmin: v.IsPlatformAdmin}
	if !v.IsPlatformAdmin && len(v.Tenants) == 1 {
		n.TenantID = v.Tenants[0].ID
	}
	return n
}

// SignupSuccessView shows a one-time plaintext API key after creation.
type SignupSuccessView struct {
	TenantID  int64
	ProjectID int64
	APIKeyID  int64
	APIKey    string
}

// APIKeyView is one API key row in the control panel key table.
type APIKeyView struct {
	ID          int64
	ProjectID   *int64
	ProjectName string
	Label       string
	// KeyType is "publishable" or "secret" (tenant.KeyType values).
	KeyType   string
	CreatedAt time.Time
	RevokedAt *time.Time
	// Scopes are the per-key feature grants currently set (e.g. "fleet",
	// "p2p_relay").
	Scopes []string
	// FleetGrantable / RelayGrantable / MatchmakerGrantable report whether
	// the matching feature is enabled for this key's tenant/project, so the
	// UI can offer a grant toggle instead of "no access". Fleet/relay need
	// their env kill switch on AND a feature_grant row; matchmaker defaults
	// to enabled.
	FleetGrantable      bool
	RelayGrantable      bool
	MatchmakerGrantable bool
}

// HasScope reports whether the key currently holds scope.
func (v APIKeyView) HasScope(scope string) bool {
	for _, s := range v.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// HasManagedScope reports whether the key holds any managed feature scope.
func (v APIKeyView) HasManagedScope() bool {
	for _, scope := range projectadmin.ManagedKeyScopes {
		if v.HasScope(scope) {
			return true
		}
	}
	return false
}

// ProjectOption is one project pickable in the API-key creation form.
type ProjectOption struct {
	ID        int64
	Name      string
	CreatedAt time.Time
}

// NewTenantView is the data rendered by the create-tenant page.
type NewTenantView struct {
	UserEmail   string
	CSRFToken   string
	Error       string
	FieldErrors map[string]string
}

// ProjectsView is the data rendered by the per-tenant projects page.
type ProjectsView struct {
	UserEmail string
	TenantID  int64
	CSRFToken string
	Projects  []ProjectOption
	Message   string
	// FleetRead and AllocationRead map a project ID to whether the member may
	// read its fleet and allocation pages. A missing ID hides the action.
	FleetRead      map[int64]bool
	AllocationRead map[int64]bool
}

// NewProjectView is the data rendered by the create-project page.
type NewProjectView struct {
	UserEmail   string
	CSRFToken   string
	TenantID    int64
	Name        string
	Error       string
	FieldErrors map[string]string
}

// NewAPIKeyView is the data rendered by the create-api-key page.
type NewAPIKeyView struct {
	UserEmail string
	CSRFToken string
	TenantID  int64
	Projects  []ProjectOption
	Label     string
	ProjectID string
	// KeyType is the currently-selected type — either "publishable"
	// (embedded in shipped game clients) or "secret" (game-server /
	// backend only). Empty during initial render to surface the default
	// selection in the form.
	KeyType     string
	Error       string
	FieldErrors map[string]string
}

// APIKeysView is the data rendered by the API-key management page.
type APIKeysView struct {
	UserEmail string
	TenantID  int64
	CSRFToken string
	Keys      []APIKeyView
	Message   string
}

// RateLimitsView renders the per-tenant rate-limit override page.
type RateLimitsView struct {
	UserEmail       string
	CSRFToken       string
	TenantID        int64
	IsPlatformAdmin bool
	// API HTTP limit (tenant-wide, platform-admin editable).
	APIOverridden   bool
	APIRate         float64
	APIBurst        float64
	APIDefaultRate  float64
	APIDefaultBurst float64
	// Realtime connection envelope (tenant-wide per service region,
	// platform-admin editable).
	ConnectionOverridden       bool
	ConnectionSustained        int64
	ConnectionCeiling          int64
	ConnectionDefaultSustained int64
	ConnectionDefaultCeiling   int64
	ConnectionEnvMax           int64
	// Per-project invite quotas (tenant-admin editable).
	Projects           []ProjectInviteLimitView
	DefaultInviterHour float64
	DefaultDomainDay   float64
	// Recipient invite limit (tenant-wide, platform-admin editable): how many
	// back-to-back invites may go to the same address (burst) and the cooldown
	// window (seconds) that gates them. RecipientOverridden is false when the
	// compiled defaults apply.
	RecipientOverridden          bool
	RecipientBurst               float64
	RecipientCooldownSecs        float64
	DefaultRecipientBurst        float64
	DefaultRecipientCooldownSecs float64
	// Storage object value-size cap in bytes. StoragePlatformDefault is the
	// config fallback; StorageTenantOverride (0 = none) is platform-admin
	// editable; per-project overrides live on each ProjectInviteLimitView.
	// StorageTotalBytes is the tenant tier's total storage quota (read-only).
	StoragePlatformDefault int64
	StorageTenantOverride  int64
	StorageTotalBytes      int64
	// QuotaOverrides lists every quota axis with its tier default and any
	// active per-tenant override (platform-admin editable).
	QuotaOverrides []QuotaOverrideRowView
	Message        string
	Error          string
}

// QuotaOverrideRowView is one quota axis on the rate-limits page: the class
// ladder default and the active override, if any. Note tells when the limit
// applies and Min is the lowest value the override input accepts.
type QuotaOverrideRowView struct {
	Axis         string
	Label        string
	DefaultLabel string
	Override     *int64
	Note         string
	Min          string
}

// ProjectInviteLimitView is one project's invite-quota override (0 = default)
// plus its storage value-size override in bytes (0 = default).
type ProjectInviteLimitView struct {
	ProjectID            int64
	ProjectName          string
	InviterPerHour       float64
	DomainPerDay         float64
	StorageOverrideBytes int64
}

// APILimitCardView is the tenant HTTP API limit card shared by the
// rate-limits and tenant-settings pages.
type APILimitCardView struct {
	TenantID        int64
	CSRFToken       string
	IsPlatformAdmin bool
	Overridden      bool
	Rate            float64
	Burst           float64
	DefaultRate     float64
	DefaultBurst    float64
}

// apiLimitCardView adapts the rate-limits view to the shared card.
func (v RateLimitsView) apiLimitCardView() APILimitCardView {
	return APILimitCardView{
		TenantID:        v.TenantID,
		CSRFToken:       v.CSRFToken,
		IsPlatformAdmin: v.IsPlatformAdmin,
		Overridden:      v.APIOverridden,
		Rate:            v.APIRate,
		Burst:           v.APIBurst,
		DefaultRate:     v.APIDefaultRate,
		DefaultBurst:    v.APIDefaultBurst,
	}
}

// HelpView is the data rendered by the in-app concepts page.
type HelpView struct {
	UserEmail string
	CSRFToken string
}

// TenantSettingsView consolidates tenant-scoped configuration on one page.
type TenantSettingsView struct {
	Tab        settingsTab
	UserEmail  string
	CSRFToken  string
	TenantID   int64
	TenantName string
	// Disabled/DisabledBy mirror tenants.disabled_at/disabled_by for the
	// tenant-status card ("tenant" self-disable or "platform").
	Disabled        bool
	DisabledBy      string
	Tier            string
	TierClass       int
	IsPlatformAdmin bool
	Message         string
	// Storage quota (shown only when the tenant is quota-enforced).
	QuotasEnforced    bool
	StorageUsedBytes  int64
	StorageLimitBytes int64
	StorageUsedLabel  string
	StorageLimitLabel string
	StoragePercent    int
	// StorageWarn is set when usage is at/over 80% of the limit.
	StorageWarn bool
	// Billing link-outs, rendered next to the change-request forms when
	// non-empty. BillingUpgradeToken is the short-lived signed handoff token
	// appended to the upgrade URL (?t=...).
	BillingPortalURL    string
	BillingUpgradeURL   string
	BillingUpgradeToken string
	// Change requests (tier upgrades / feature grants / quota overrides) —
	// tenant self-service.
	ChangeRequests    []ChangeRequestView
	UpgradeTargets    []FeatureOptionView // class targets above the current tier
	FeatureOptions    []FeatureOptionView
	QuotaAxisOptions  []FeatureOptionView // quota axes a tenant may request an override for
	CanRequestUpgrade bool
	// AdminFeatureGrants lets a platform admin toggle a tenant's feature grants
	// directly (mirroring the direct tier change). Rendered only when
	// IsPlatformAdmin is set.
	AdminFeatureGrants []AdminFeatureGrantView
	// CustomTokenPublicKey is the tenant's custom-token verification key
	// (PEM). Public material — displayed in full for easy comparison.
	CustomTokenPublicKey string
	FieldErrors          map[string]string
}

// AdminFeatureGrantView is one directly-grantable feature shown to a platform
// admin, with its current enabled state and whether the server-side switch
// permits serving it.
type AdminFeatureGrantView struct {
	Value      string
	Label      string
	Enabled    bool
	EnvAllowed bool
}

// FeatureOptionView is one requestable feature offered in the change-request
// form (grant-able env switch on, not already held).
type FeatureOptionView struct {
	Value string
	Label string
}

// ChangeRequestView is one of the tenant's own change requests, rendered on the
// tenant settings page with its status and (if denied) the review reason.
type ChangeRequestView struct {
	Kind         string
	Detail       string
	Note         string
	Status       string
	ReviewReason string
	CreatedAt    time.Time
}

// ChangeRequestsView is the platform-admin pending-review queue.
type ChangeRequestsView struct {
	UserEmail string
	CSRFToken string
	Requests  []PendingChangeRequestView
	Message   string
}

// PendingChangeRequestView is one row in the platform-admin change-request
// queue.
type PendingChangeRequestView struct {
	ID          int64
	TenantID    int64
	TenantName  string
	CurrentTier string
	Kind        string
	Target      string
	Note        string
	Requester   string
	CreatedAt   time.Time
	// Warning is shown above the approve button, for example for the agones
	// backend grant while Agones project isolation is off.
	Warning string
}

// ProjectSettingsView consolidates project-scoped configuration on one page.
type ProjectSettingsView struct {
	Tab         settingsTab
	UserEmail   string
	CSRFToken   string
	TenantID    int64
	ProjectID   int64
	ProjectName string
	CreatedAt   time.Time
	Message     string
	// Per-project invite quotas (editable, 0 = default).
	InviterPerHour     float64
	DomainPerDay       float64
	DefaultInviterHour float64
	DefaultDomainDay   float64
	RemoteConfig       string
	// RemoteConfigRevisions are the kept revisions, newest first.
	RemoteConfigRevisions []RevisionView
	// Steam sign-in credentials. The Web API key is write-only: the view
	// carries only whether one is stored, never its value.
	SteamAppID         string
	SteamKeyConfigured bool
	// ManagementAPIEnabled shows the link to the management token page.
	ManagementAPIEnabled bool
	// AllowedOrigins is the project's browser origin list, one per line.
	AllowedOrigins    string
	MaxAllowedOrigins int
	// OriginDelay is how long a saved list takes to reach each server.
	OriginDelay string
	FieldErrors map[string]string
}

// ServerSettingsView renders the read-only server settings page.
type ServerSettingsView struct {
	UserEmail string
	CSRFToken string
	Snapshot  ServerSettingsSnapshot
}

// AccountView is the data rendered by the control panel account page.
type AccountView struct {
	UserEmail   string
	CSRFToken   string
	Message     string
	Error       string
	FieldErrors map[string]string
	// TwoFactorAvailable is false when the server has no TWO_FACTOR_ENC_KEY;
	// the 2FA card then explains enrollment is off instead of offering it.
	TwoFactorAvailable   bool
	TwoFactorEnabled     bool
	BackupCodesRemaining int
	// HasPassword is false for a user who signs in only through a provider.
	// The page then does not offer two-factor setup, and the other forms do
	// not ask for a current password.
	HasPassword   bool
	SignInMethods []SSOProviderView
}

// TwoFactorChallengeView is the data rendered by the login TOTP challenge.
type TwoFactorChallengeView struct {
	Error string
}

// TwoFactorSetupView is the data rendered by the 2FA enrollment page.
type TwoFactorSetupView struct {
	UserEmail string
	CSRFToken string
	// QRDataURI is a server-generated PNG data URI; both CSPs allow
	// img-src data:.
	QRDataURI string
	// Secret is the base32 secret in display grouping for manual entry.
	Secret string
	Error  string
}

// TwoFactorBackupCodesView shows freshly generated backup codes, once.
type TwoFactorBackupCodesView struct {
	UserEmail string
	CSRFToken string
	Message   string
	Codes     []string
}

// TeamMemberView is one row of the tenant team table.
type TeamMemberView struct {
	MembershipID    int64
	UserID          int64
	Email           string
	Role            string
	IsPlatformAdmin bool
	LastLoginAt     time.Time
	JoinedAt        time.Time
	// FleetOperator reports whether the member holds the à-la-carte
	// role:fleet_operator grant in this tenant (in addition to their
	// membership role).
	FleetOperator bool
}

// PendingInviteView is one row of the pending-invitations table.
type PendingInviteView struct {
	ID          int64
	Email       string
	Role        string
	InvitedByID int64
	ExpiresAt   time.Time
	CreatedAt   time.Time
}

// TeamView is the data rendered by the tenant team page.
type TeamView struct {
	UserEmail string
	CSRFToken string
	TenantID  int64
	IsOwnerID int64
	Members   []TeamMemberView
	Pending   []PendingInviteView
	Message   string
	Error     string
	// FleetEnabled mirrors the FEATURE_FLEET_ENABLED switch. The fleet-operator
	// grant control only appears when fleets are enabled — granting it while
	// the feature is off would be a no-op (all fleet surfaces 404).
	FleetEnabled bool
}

// InviteTeamView is the data rendered by the invite-teammate form.
type InviteTeamView struct {
	UserEmail   string
	CSRFToken   string
	TenantID    int64
	Email       string
	Role        string
	Error       string
	FieldErrors map[string]string
}

// PlatformTeamView is the data rendered by the platform admin team page.
type PlatformTeamView struct {
	UserEmail string
	CSRFToken string
	Admins    []TeamMemberView
	Pending   []PendingInviteView
	Message   string
	Error     string
}

// InvitePlatformAdminView is the form rendered to invite another platform admin.
type InvitePlatformAdminView struct {
	UserEmail   string
	CSRFToken   string
	Email       string
	Error       string
	FieldErrors map[string]string
}

// InvitePlayerView is the data rendered by the player invite form.
type InvitePlayerView struct {
	UserEmail   string
	CSRFToken   string
	TenantID    int64
	ProjectID   int64
	Email       string
	Error       string
	FieldErrors map[string]string
}

// UserView is one row of the /admin/users table.
type UserView struct {
	ID              int64
	Email           string
	IsPlatformAdmin bool
	DisabledAt      time.Time
	LastLoginAt     time.Time
	CreatedAt       time.Time
	TenantCount     int64
	IsSelf          bool // hides the disable button for the current actor
}

// PlatformUsersView is the data rendered by /v1/control-panel/admin/users.
type PlatformUsersView struct {
	UserEmail string
	CSRFToken string
	Search    string
	Users     []UserView
	Total     int64
	Page      int
	HasPrev   bool
	HasNext   bool
	Message   string
}

// PlayerAccountView is one row in the platform-admin player-accounts list.
type PlayerAccountView struct {
	ID         string // UUID
	Email      string
	Verified   bool
	Disabled   bool
	HasDisplay bool
	CreatedAt  time.Time
}

// PlayerAccountsView is the data rendered by /v1/control-panel/admin/player-accounts.
type PlayerAccountsView struct {
	UserEmail string
	CSRFToken string
	Search    string
	Accounts  []PlayerAccountView
	// HasMore is true when the list is cut at playerAccountsSearchLimit.
	HasMore bool
	Message string
}

// LinkedProjectView is one project a global account is linked to.
type LinkedProjectView struct {
	TenantID    int64
	ProjectID   int64
	ProjectName string
	ExternalID  string
}

// PlayerAccountDetailView renders a single account with its linked projects.
type PlayerAccountDetailView struct {
	UserEmail   string
	CSRFToken   string
	ID          string
	Email       string
	DisplayName string
	Verified    bool
	Disabled    bool
	CreatedAt   time.Time
	Projects    []LinkedProjectView
	Message     string
}

// AcceptInviteView is the data rendered by the invite acceptance page.
type AcceptInviteView struct {
	Code        string
	Email       string
	Role        string
	TenantName  string
	IsPlatform  bool
	NewUser     bool // true means we need to collect a password
	Error       string
	FieldErrors map[string]string
	ExpiresAt   time.Time
	AcceptedAt  time.Time
	CSRFToken   string
	Providers   []SSOProviderView
	// Notice is a message from a provider round trip, shown with the form.
	Notice string
}

// AllocationView is one row in the fleet list and the snapshot on the
// allocation-detail page.
type AllocationView struct {
	ID         int64
	ProjectID  int64
	Backend    string
	BackendRef string
	Region     string
	Address    string
	Status     string
}

// EventView is one ring-buffer entry on the fleet detail timeline.
type EventView struct {
	ID         int64
	Status     string
	Address    string
	ErrMessage string
	CreatedAt  time.Time
}

// FleetView is the data rendered by the per-project fleet page.
type FleetView struct {
	UserEmail       string
	CSRFToken       string
	TenantID        int64
	ProjectID       int64
	BackendName     string
	Enabled         bool
	IncludeTerminal bool
	// Connections are the backend connections of the project, shown next to
	// the platform default backend.
	Connections []ConnectionRowView
	Allocations []AllocationView
	Total       int64
	Page        int
	HasPrev     bool
	HasNext     bool
	Message     string
}

// FleetDetailView is the data rendered by the per-allocation page.
type FleetDetailView struct {
	UserEmail  string
	CSRFToken  string
	TenantID   int64
	ProjectID  int64
	Allocation AllocationView
	Events     []EventView
	Message    string
}

// NewAllocationView is the data rendered by the manual-allocate form.
type NewAllocationView struct {
	UserEmail   string
	CSRFToken   string
	TenantID    int64
	ProjectID   int64
	BackendName string
	Enabled     bool
	Fleet       string
	Fleets      []FleetOption
	Region      string
	GameMode    string
	Capacity    int
	Error       string
	FieldErrors map[string]string
}

// FleetOption is one entry in the fleet dropdown on the manual-allocate
// form. BackendMatches is false when the template's backend doesn't match
// what ggscale is running; the form disables those options with a hint.
type FleetOption struct {
	ID                int64
	Name              string
	Backend           string
	BackendMatches    bool
	BackendConfigured string
	// Connection is the name of the live backend connection of the fleet;
	// empty for a fleet on the platform default.
	Connection string
	// Note is why a fleet that cannot start is not available, when it is
	// not a backend mismatch.
	Note string
}

// FleetTargetView is where a fleet starts its game servers: the platform
// default, or a connection with its stored health.
type FleetTargetView struct {
	Name         string
	OnConnection bool
	// Live means the connection is a live connection of the project.
	Live   bool
	Health *ConnectionHealthView
	// Note is the fixed note of a tenant without the grants.
	Note string
}

// ConnectionOptionView is one backend connection in the choice of a fleet
// form.
type ConnectionOptionView struct {
	ID     int64
	Name   string
	Plugin string
}

// ProjectConnectionsView is the backend connections of one project on the
// tenant backends page.
type ProjectConnectionsView struct {
	ProjectID   int64
	ProjectName string
	Connections []ConnectionRowView
}

// NoFleetBackendView is the data rendered by a fleet detail page when no
// fleet backend is set.
type NoFleetBackendView struct {
	UserEmail string
	CSRFToken string
	TenantID  int64
	ProjectID int64
	Title     string
	Active    navDestination
}

// FleetsListView is the data rendered by /fleets.
type FleetsListView struct {
	UserEmail         string
	CSRFToken         string
	TenantID          int64
	ProjectID         int64
	BackendConfigured string
	Enabled           bool
	Fleets            []FleetRowView
	// DeletedFleets have a restore button. Only ID, Name, and Backend are set.
	DeletedFleets []FleetRowView
	Message       string
	// ConnectionsLink shows the link to the backend connections: the server
	// serves them and the user may read them.
	ConnectionsLink bool
}

// FleetRowView is one row on the fleets list.
type FleetRowView struct {
	ID             int64
	Name           string
	Backend        string
	BackendMatches bool
	Summary        string
	RunsOn         FleetTargetView
	// NeedsConfigEntry marks a saved config value that cannot be used, for
	// example after a change of the connection settings.
	NeedsConfigEntry bool
}

// NewFleetView is the data rendered by /fleets/new and the create form.
type NewFleetView struct {
	UserEmail         string
	CSRFToken         string
	TenantID          int64
	ProjectID         int64
	BackendConfigured string
	Name              string
	Backend           string
	Config            map[string]string
	// Saved marks the edit form: a plugin config key has a saved value that
	// the form does not show.
	Saved bool
	// Retry marks a form shown again after a failed save: the typed plugin
	// values are not shown, so they must be entered again.
	Retry bool
	// AgonesProjectIsolation shows the note that the server sets the namespace.
	AgonesProjectIsolation bool
	Error                  string
	FieldErrors            map[string]string
	// ShowConnections shows the choice of the platform default or one of
	// Connections. ConnectionID is the chosen id, "" for the default.
	ShowConnections bool
	Connections     []ConnectionOptionView
	ConnectionID    string
}

// EditFleetView is the data rendered by /fleets/{id}.
type EditFleetView struct {
	UserEmail         string
	CSRFToken         string
	TenantID          int64
	ProjectID         int64
	FleetID           int64
	Name              string
	Backend           string
	Config            map[string]string
	BackendConfigured string
	// RunsOn is where the fleet starts its game servers now.
	RunsOn FleetTargetView
	// NeedsConfigEntry marks a saved config value that cannot be used: the
	// fleet does not start until the config is entered again.
	NeedsConfigEntry bool
	// ShowConnections shows the choice of the platform default or one of
	// Connections, the connections of the plugin of the fleet backend.
	ShowConnections bool
	Connections     []ConnectionOptionView
	ConnectionID    string
	// Retry marks the form shown again after a failed save.
	Retry bool
	// AgonesProjectIsolation shows the note that the server sets the namespace.
	AgonesProjectIsolation bool
	Error                  string
	FieldErrors            map[string]string
}

// ConnectionsBase is the part that each fleet connection page has.
type ConnectionsBase struct {
	UserEmail string
	CSRFToken string
	TenantID  int64
	ProjectID int64
	Message   string
}

// ConnectionsListView is the data rendered by /fleets/connections.
type ConnectionsListView struct {
	ConnectionsBase
	// Locked means the tenant does not have the grants: the page explains
	// the feature and offers a change request for each feature in Request.
	Locked      bool
	Request     []FeatureOptionView
	CanManage   bool
	Connections []ConnectionRowView
}

// ConnectionRowView is one connection on the list.
type ConnectionRowView struct {
	ID     int64
	Name   string
	Plugin string
	Health ConnectionHealthView
}

// ConnectionHealthView is the stored health of a connection: the fixed text
// of its class and the time of the check.
type ConnectionHealthView struct {
	Class     string
	Text      string
	CheckedAt *time.Time
}

// ConnectionFormView is the data of the create form (ConnectionID 0) and of
// the detail page with its change form.
type ConnectionFormView struct {
	ConnectionsBase
	ConnectionID int64
	Version      int64
	Name         string
	Plugin       string
	// Plugins are the plugins that the create form offers.
	Plugins []string
	Fields  []ConnectionFieldView
	Health  ConnectionHealthView
	// CanManage shows the write controls. Each write checks the right again.
	CanManage bool
	// PluginMissing means this server does not load the plugin of the
	// connection now, so it has no field list and no change form.
	PluginMissing bool
	Error         string
	// NameError is the field error of the name input.
	NameError string
	// SecretHelp shows, on a form with a secret field, that a change of a
	// setting can ask for each secret again.
	SecretHelp bool
}

// ConnectionFieldView is one field of the connection form, from the field
// list of the plugin. It never holds a secret value.
type ConnectionFieldView struct {
	Key               string
	Label             string
	Help              string
	Type              string
	Required          bool
	LockedWhileActive bool
	Options           []string
	MaxLength         int
	// Value is the plain value. A secret field has none.
	Value string
	// SecretSet means a secret value is stored.
	SecretSet bool
	// CanClear shows the remove box of an optional secret that is set, and
	// Clear checks it.
	CanClear bool
	Clear    bool
	// Error is the field error of the input, a secret input too. It is a
	// fixed text that names the field key and never a value.
	Error string
}

// DeallocateConfirmView is the data rendered by the type-the-ID confirm page.
type DeallocateConfirmView struct {
	UserEmail  string
	CSRFToken  string
	TenantID   int64
	ProjectID  int64
	Allocation AllocationView
	Error      string
}

// BackendRowView is one backend row on the tenant backends page.
type BackendRowView struct {
	Name            string
	AllocationCount int64
}

// FleetBackendsView is the data rendered by the tenant-scoped backends page.
type FleetBackendsView struct {
	UserEmail      string
	CSRFToken      string
	TenantID       int64
	ConfiguredName string
	Enabled        bool
	HealthErr      string
	Backends       []BackendRowView
	// Connections are the backend connections of each project with their
	// stored health. The page makes no call to a connection.
	Connections []ProjectConnectionsView
}

// MatchmakerBucketView is one (mode, region, game_mode, status) bucket row.
// MinCount/MaxCount are the spread across the bucket's tickets.
type MatchmakerBucketView struct {
	Mode     string
	Region   string
	GameMode string
	Status   string
	Count    int64
	Oldest   time.Time
	MinCount int
	MaxCount int
}

// MatchmakerMatchCountView is the matches-formed count for one mode within
// the match retention window.
type MatchmakerMatchCountView struct {
	Mode  string
	Count int64
}

// MatchmakerQueueView is the data rendered by the matchmaker queue page.
type MatchmakerQueueView struct {
	UserEmail string
	CSRFToken string
	TenantID  int64
	ProjectID int64
	Buckets   []MatchmakerBucketView
	Matches   []MatchmakerMatchCountView
}

// PlatformPluginsView is the data rendered by /admin/plugins.
type PlatformPluginsView struct {
	UserEmail string
	CSRFToken string
	Snapshot  *PluginSnapshot
}

// OperatorReleaseView is the data rendered by /admin/fleet-release.
type OperatorReleaseView struct {
	UserEmail string
	CSRFToken string
	Message   string
	// Off means this server has no fleet backend.
	Off  bool
	Rows []OperatorReleaseRowView
	// Cut means more rows wait than the list shows.
	Cut bool
}

// OperatorReleaseRowView is one server that no backend of this server may
// be able to stop. It has ids, the backend name, the status and the reason
// only: no connection setting, no address, no backend reference and no
// secret.
type OperatorReleaseRowView struct {
	AllocationID int64
	TenantID     int64
	ProjectID    int64
	ConnectionID *int64
	Backend      string
	Status       string
	Reason       string
	StopFailures int64
	RequestedAt  time.Time
	Age          string
}

func stringFromInt(n int64) string {
	return strconv.FormatInt(n, 10)
}

func approximateTotalLabel(total int64, hasNext bool) string {
	if hasNext {
		return "at least " + stringFromInt(total)
	}
	return stringFromInt(total)
}

// fleetBackendKind buckets a fleet.backend value into one of two groups so
// the create-form switch stays exhaustive without duplicating the check at
// every call site: "agones" for the Agones plugin (plugin:agones), with its
// known fields, and "plugin" for each other plugin, with free-form fields.
// Agones is the default.
func fleetBackendKind(backend string) string {
	if strings.HasPrefix(backend, "plugin") && backend != fleet.AgonesBackend {
		return "plugin"
	}
	return "agones"
}

// fleetPluginOption is the backend value the free-form plugin choice stores:
// the configured plugin:<name>, or the bare "plugin" when none is configured
// or the configured plugin is the Agones plugin, which has its own choice.
func fleetPluginOption(configured string) string {
	if strings.HasPrefix(configured, "plugin:") && configured != fleet.AgonesBackend {
		return configured
	}
	return "plugin"
}

// editToNewFleetView projects an EditFleetView onto the NewFleetView shape
// so EditFleetPage can reuse FleetBackendFieldsFragment. templ struggles
// with multi-line struct literals inside @-calls; the named helper keeps
// the call site one expression.
func editToNewFleetView(vm EditFleetView) NewFleetView {
	return NewFleetView{
		TenantID:    vm.TenantID,
		ProjectID:   vm.ProjectID,
		Backend:     vm.Backend,
		Config:      vm.Config,
		Saved:       true,
		Retry:       vm.Retry,
		FieldErrors: vm.FieldErrors,

		AgonesProjectIsolation: vm.AgonesProjectIsolation,
	}
}

// sortedConfigKeys returns the keys of a fleet config in order, so a form
// shows its rows in the same order each time.
func sortedConfigKeys(cfg map[string]string) []string {
	return slices.Sorted(maps.Keys(cfg))
}

// fleetSelectorLabels strips the "selector." prefix from a fleet's config
// map so the agones create form can render one input row per label.
func fleetSelectorLabels(cfg map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range cfg {
		if rest, ok := strings.CutPrefix(k, "selector."); ok && rest != "" {
			out[rest] = v
		}
	}
	return out
}

// allocationsBasePathTpl is the templ-side equivalent of allocationsBasePath
// in allocations.go; both must agree on the path shape.
func allocationsBasePathTpl(tenantID, projectID int64) string {
	return pathTenantsPrefix + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectID, 10) + "/allocations"
}

// fleetsBasePathTpl is the templ-side equivalent of fleetsBasePath.
func fleetsBasePathTpl(tenantID, projectID int64) string {
	return pathTenantsPrefix + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectID, 10) + "/fleets"
}

// LeaderboardsListView renders a project's leaderboard list page.
type LeaderboardsListView struct {
	UserEmail    string
	CSRFToken    string
	TenantID     int64
	ProjectID    int64
	Leaderboards []LeaderboardRowView
	Deleted      []projectadmin.DeletedLeaderboard
	Message      string
}

// LeaderboardRowView is one leaderboard row in the list.
type LeaderboardRowView struct {
	ID        int64
	Name      string
	SortOrder string
	CreatedAt time.Time
}

// LeaderboardFormView renders the create- and edit-leaderboard forms.
// LeaderboardID is zero on create. The feature fields are raw form strings so
// a rejected submission re-renders exactly what the user typed; ScoreOperator
// is only selectable on create and displays read-only on edit.
type LeaderboardFormView struct {
	UserEmail         string
	CSRFToken         string
	TenantID          int64
	ProjectID         int64
	LeaderboardID     int64
	Name              string
	SortOrder         string
	ScoreOperator     string
	ClientSubmissions bool
	ScoreMin          string
	ScoreMax          string
	ResetSchedule     string
	AttemptCap        string
	Metadata          string
	CurrentPeriod     int32
	Revisions         []RevisionView
	Message           string
	Error             string
	FieldErrors       map[string]string
}

// fleetQuery preserves the include-terminal toggle + current page across
// the polled fragment URL so the timer-driven refresh doesn't reset filters.
func fleetQuery(vm FleetView) string {
	q := "page=" + strconv.Itoa(vm.Page)
	if vm.IncludeTerminal {
		q += "&all=1"
	}
	return q
}

func capacityString(c int) string {
	if c <= 0 {
		return "1"
	}
	return strconv.Itoa(c)
}

// allocationTerminal mirrors fleet.Status.IsTerminal for use in templates,
// which only see the string form of status.
func allocationTerminal(status string) bool {
	return status == "shutdown" || status == "failed"
}

// emailLineBreak splits an email before its "@", so a narrow table cell
// wraps it there and not inside the name.
func emailLineBreak(email string) (local, domain string) {
	i := strings.LastIndex(email, "@")
	if i <= 0 {
		return email, ""
	}
	return email[:i], email[i:]
}

func timeString(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	// The explicit suffix keeps operators in other timezones from reading
	// the value as local time.
	return t.UTC().Format("15:04 2006/01/02") + " UTC"
}

// orDash renders an em dash for empty config values on the read-only server
// settings page.
func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// projectSettingsPathTpl builds the project settings page path.
func projectSettingsPathTpl(tenantID, projectID int64) string {
	return pathTenantsPrefix + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectID, 10) + "/settings"
}

func csrfHeaders(token string) string {
	body, err := json.Marshal(map[string]string{csrfHeader: token})
	if err != nil {
		return "{}"
	}
	return string(body)
}
