package rbac

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/model"
	stringadapter "github.com/casbin/casbin/v3/persist/string-adapter"
	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/tenant"
)

//go:embed model.conf
var modelFS embed.FS

// DefaultPolicyReloadInterval is the default of RBAC_POLICY_RELOAD_INTERVAL:
// how often each app instance reloads the Casbin policy from Postgres. A role
// change takes effect at once on the instance that served it and within this
// time on every other instance.
const DefaultPolicyReloadInterval = 10 * time.Second

// DefaultFeatureGrantCacheTTL is the default of FEATURE_GRANT_CACHE_TTL: how
// long a grant decision is cached for each (tenant, project, feature). A grant
// change takes effect at once on the instance that served it (see
// InvalidateFeatureGrants) and within this time on every other instance.
// Feature grants gate paid infra (relay, dedicated servers, fleet backends),
// not data access.
const DefaultFeatureGrantCacheTTL = 5 * time.Second

// Options tune an Authorizer. A zero value uses the default.
type Options struct {
	PolicyReloadInterval time.Duration
	FeatureGrantCacheTTL time.Duration
}

func (o Options) withDefaults() Options {
	if o.PolicyReloadInterval <= 0 {
		o.PolicyReloadInterval = DefaultPolicyReloadInterval
	}
	if o.FeatureGrantCacheTTL <= 0 {
		o.FeatureGrantCacheTTL = DefaultFeatureGrantCacheTTL
	}
	return o
}

// ErrAuthorizerUnavailable is returned when a mutating RBAC operation is called
// without a configured authorizer.
var ErrAuthorizerUnavailable = errors.New("rbac: authorizer unavailable")

// Actions are the stable Casbin action names used by routes and policies.
const (
	ActionRead       = "read"
	ActionCreate     = "create"
	ActionUpdate     = "update"
	ActionDelete     = "delete"
	ActionManage     = "manage"
	ActionInvite     = "invite"
	ActionRevoke     = "revoke"
	ActionDisable    = "disable"
	ActionAllocate   = "allocate"
	ActionDeallocate = "deallocate"
	// #nosec G101 -- This is a Casbin action name, not a credential value.
	ActionIssueCredentials = "issue_credentials"
	ActionCreateTicket     = "create_ticket"
	ActionSubmit           = "submit"
	ActionVerify           = "verify"
	ActionConnect          = "connect"
)

// Objects are the stable Casbin object names used by routes and policies.
const (
	ObjectTenant           = "tenant"
	ObjectProject          = "project"
	ObjectAPIKeySecret     = "api_key:secret"
	ObjectAPIKeyPublic     = "api_key:publishable"
	ObjectTeam             = "team"
	ObjectAudit            = "audit"
	ObjectAuth             = "auth"
	ObjectProfile          = "profile"
	ObjectStorage          = "storage"
	ObjectFriends          = "friends"
	ObjectLeaderboard      = "leaderboard"
	ObjectRealtime         = "realtime"
	ObjectPlayer           = "player"
	ObjectCustomToken      = "custom_token"
	ObjectFeatureRequest   = "feature_request"
	ObjectControlPanelUser = "control_panel_user"
	ObjectPlatformPlugins  = "platform:plugins"
)

// Roles are the stable Casbin role names used in grouping policy.
const (
	RolePlatformOwner   = "role:platform_owner"
	RolePlatformAdmin   = "role:platform_admin"
	RolePlatformSupport = "role:platform_support"

	RoleTenantOwner   = "role:tenant_owner"
	RoleTenantAdmin   = "role:tenant_admin"
	RoleSecurityAdmin = "role:security_admin"
	RoleDeveloper     = "role:developer"
	RoleSupport       = "role:support"
	RoleAnalyst       = "role:analyst"
	RoleFleetOperator = "role:fleet_operator"

	RolePlayerStandard = "role:player_standard"
	RolePlayerVerified = "role:player_verified"
	RolePlayerBanned   = "role:player_banned"

	RoleAPIClient       = "role:api_client"
	RoleAPIServer       = "role:api_server"
	RoleAPIFleetRuntime = "role:api_fleet_runtime"
)

// Feature is the name of a high-risk tenant or project feature gate.
type Feature string

// Features are database-backed gates layered on top of Casbin permissions.
const (
	FeatureP2PRelay           Feature = "p2p_relay"
	FeatureDedicatedServers   Feature = "dedicated_servers"
	FeatureFleetPluginBackend Feature = "fleet_plugin_backend"
	FeatureMatchmaker         Feature = "matchmaker"
	// FeatureFleetConnections lets the projects of a tenant use their own
	// fleet backend connections instead of the platform default.
	FeatureFleetConnections Feature = "fleet_connections"

	// FeatureFleetAgonesBackend gates nothing now: the Agones backend is the
	// plugin plugin:agones and needs FeatureFleetPluginBackend. Old rows keep
	// the name, so it stays a valid stored value that the server can list.
	FeatureFleetAgonesBackend Feature = "fleet_agones_backend"
)

// featureDefault is the answer when no feature_grants row exists. High-risk
// features are deny-by-default; matchmaker works out of the box and needs an
// explicit enabled=false row to turn off.
func featureDefault(feature Feature) bool {
	return feature == FeatureMatchmaker
}

// Authorizer wraps the Casbin enforcer and feature-grant checks.
type Authorizer struct {
	enforcer *casbin.SyncedEnforcer
	// reloadMu lets one policy load run at a time. Two loads that overlap can
	// end in the wrong order, and the older rows then win.
	reloadMu     sync.Mutex
	stopReload   func()
	pool         *db.Pool
	featureCache map[featureCacheKey]featureCacheEntry
	featureTTL   time.Duration
	// featureDrops counts InvalidateFeatureGrants calls, so a grant read that
	// was in flight during one does not store its result.
	featureDrops     uint64
	featureOverrides map[Feature]bool
	featureMu        sync.Mutex
}

// OverrideFeatureForTest forces FeatureEnabled to report the given value for a
// feature, bypassing the backing store. Intended for unit tests that drive a
// feature-gated handler without a database.
func (a *Authorizer) OverrideFeatureForTest(feature Feature, enabled bool) {
	a.featureMu.Lock()
	defer a.featureMu.Unlock()
	if a.featureOverrides == nil {
		a.featureOverrides = make(map[Feature]bool)
	}
	a.featureOverrides[feature] = enabled
}

type featureCacheKey struct {
	tenantID  int64
	projectID int64
	feature   Feature
}

type featureCacheEntry struct {
	enabled   bool
	expiresAt time.Time
}

// NewAuthorizer loads persisted Casbin policy from Postgres with the default
// Options.
func NewAuthorizer(pool *db.Pool) (*Authorizer, error) {
	return NewAuthorizerWithOptions(pool, Options{})
}

// NewAuthorizerWithOptions is NewAuthorizer with tuned cache times.
func NewAuthorizerWithOptions(pool *db.Pool, opts Options) (*Authorizer, error) {
	if pool == nil {
		return nil, fmt.Errorf("rbac: pool is required")
	}
	opts = opts.withDefaults()
	e, err := newEnforcer(newAdapter(pool), true)
	if err != nil {
		return nil, err
	}
	stop := make(chan struct{})
	a := &Authorizer{
		enforcer:     e,
		stopReload:   sync.OnceFunc(func() { close(stop) }),
		pool:         pool,
		featureCache: make(map[featureCacheKey]featureCacheEntry),
		featureTTL:   opts.FeatureGrantCacheTTL,
	}
	go a.reloadEvery(opts.PolicyReloadInterval, stop)
	return a, nil
}

func (a *Authorizer) reloadEvery(interval time.Duration, stop <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := a.ReloadPolicy(); err != nil {
				slog.Warn("rbac: timed policy reload", "err", err)
			}
		}
	}
}

// NewMemoryAuthorizer builds an authorizer with the default policy in memory.
func NewMemoryAuthorizer() (*Authorizer, error) {
	e, err := newEnforcer(stringadapter.NewAdapter(defaultPolicyCSV), false)
	if err != nil {
		return nil, err
	}
	return &Authorizer{
		enforcer:     e,
		featureCache: make(map[featureCacheKey]featureCacheEntry),
		featureTTL:   DefaultFeatureGrantCacheTTL,
	}, nil
}

// Close stops background policy reload.
func (a *Authorizer) Close() {
	if a == nil || a.stopReload == nil {
		return
	}
	a.stopReload()
}

// PolicyRules returns the enforcer's p-rules as [subject, domain, object,
// action] tuples. It is the code's source of truth for the static policy and
// lets tests assert the persisted migration seed has not drifted from it.
func (a *Authorizer) PolicyRules() ([][]string, error) {
	if a == nil {
		return nil, ErrAuthorizerUnavailable
	}
	return a.enforcer.GetPolicy()
}

// ReloadPolicy refreshes the in-memory enforcer from persistent policy. It
// reads the rows after an earlier load ended, so it always has the changes
// that were committed before the call.
func (a *Authorizer) ReloadPolicy() error {
	if a == nil {
		return nil
	}
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()
	if err := a.enforcer.LoadPolicy(); err != nil {
		return fmt.Errorf("rbac: reload policy: %w", err)
	}
	return nil
}

func newEnforcer(adapter any, autoSave bool) (*casbin.SyncedEnforcer, error) {
	text, err := modelFS.ReadFile("model.conf")
	if err != nil {
		return nil, fmt.Errorf("rbac: read model: %w", err)
	}
	m, err := model.NewModelFromString(string(text))
	if err != nil {
		return nil, fmt.Errorf("rbac: parse model: %w", err)
	}
	e, err := casbin.NewSyncedEnforcer(m, adapter)
	if err != nil {
		return nil, fmt.Errorf("rbac: new enforcer: %w", err)
	}
	e.EnableAutoSave(autoSave)
	return e, nil
}

// CanControlPanel reports whether a control panel user can perform act on obj
// in a tenant's control panel. All capability comes from policy: platform
// admins are granted through the role:platform_admin grouping row in domain
// "*", not a code-level bypass.
func (a *Authorizer) CanControlPanel(userID, tenantID int64, obj, act string) (bool, error) {
	if a == nil {
		return false, nil
	}
	return a.enforce(ControlPanelSubject(userID), TenantDomain(tenantID), obj, act)
}

// CanAPIKey reports whether an API key can perform act on obj.
func (a *Authorizer) CanAPIKey(key tenant.APIKey, obj, act string) (bool, error) {
	if a == nil {
		return false, nil
	}
	dom := TenantDomain(key.TenantID)
	allowed, err := a.enforce(APIKeySubject(key.ID), dom, obj, act)
	if err != nil || allowed {
		return allowed, err
	}
	role, ok := APIKeyRole(key.Type)
	if !ok {
		return false, nil
	}
	return a.enforce(role, dom, obj, act)
}

// CanPlayer reports whether a player can perform act on obj.
func (a *Authorizer) CanPlayer(tenantID, playerID int64, obj, act string) (bool, error) {
	if a == nil {
		return false, nil
	}
	dom := TenantDomain(tenantID)
	allowed, err := a.enforce(PlayerSubject(playerID), dom, obj, act)
	if err != nil || allowed {
		return allowed, err
	}
	return a.enforce(RolePlayerStandard, dom, obj, act)
}

// FeatureEnabled reports whether a feature is enabled for the tenant/project,
// falling back to the feature's default when no feature_grants row exists.
func (a *Authorizer) FeatureEnabled(ctx context.Context, tenantID, projectID int64, feature Feature) (bool, error) {
	return a.featureEnabled(ctx, tenantID, projectID, feature, func(fn func(pgx.Tx) error) error {
		return a.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", strconv.FormatInt(tenantID, 10)); err != nil {
				return err
			}
			return fn(tx)
		})
	})
}

// FeatureEnabledTx is FeatureEnabled for a caller that already has a
// transaction of the tenant. Such a caller must not take a second connection:
// when enough of them wait for one, the pool is empty and nobody continues.
func (a *Authorizer) FeatureEnabledTx(ctx context.Context, tx pgx.Tx, tenantID, projectID int64, feature Feature) (bool, error) {
	return a.featureEnabled(ctx, tenantID, projectID, feature, func(fn func(pgx.Tx) error) error { return fn(tx) })
}

// FeatureGrantedTx reads the grant row in tx and never uses the process
// cache, so it sees a grant removal that another host committed a moment ago.
// A check that must not act on a removed grant (for example the insert of an
// allocation on a project fleet connection) calls it after the cached check.
// It does not write the cache. A nil authorizer, an authorizer with no pool
// and the test override answer as for FeatureEnabled.
func (a *Authorizer) FeatureGrantedTx(ctx context.Context, tx pgx.Tx, tenantID, projectID int64, feature Feature) (bool, error) {
	if enabled, fixed := a.fixedFeature(feature); fixed {
		return enabled, nil
	}
	enabled, found, err := readGrant(ctx, tx, tenantID, projectID, feature)
	if err != nil {
		return false, err
	}
	if !found {
		return featureDefault(feature), nil
	}
	return enabled, nil
}

// fixedFeature returns the answer that needs no database read: the default
// for a nil authorizer or one with no pool, or the test override.
func (a *Authorizer) fixedFeature(feature Feature) (enabled, fixed bool) {
	if a == nil {
		return featureDefault(feature), true
	}
	a.featureMu.Lock()
	v, ok := a.featureOverrides[feature]
	a.featureMu.Unlock()
	if ok {
		return v, true
	}
	if a.pool == nil {
		return featureDefault(feature), true
	}
	return false, false
}

// readGrant reads the grant row of the feature: a project row wins over the
// tenant row. found is false when the tenant has neither.
func readGrant(ctx context.Context, tx pgx.Tx, tenantID, projectID int64, feature Feature) (enabled, found bool, err error) {
	const query = `
SELECT enabled
FROM feature_grants
WHERE tenant_id = $1
  AND feature = $2
  AND (
    project_id IS NULL
    OR ($3::bigint > 0 AND project_id = $3)
  )
ORDER BY (project_id IS NULL), updated_at DESC, id DESC
LIMIT 1`
	err = tx.QueryRow(ctx, query, tenantID, string(feature), projectID).Scan(&enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return enabled, true, nil
}

// featureEnabled runs its query with inTx when the answer is not in the cache.
func (a *Authorizer) featureEnabled(ctx context.Context, tenantID, projectID int64, feature Feature, inTx func(func(pgx.Tx) error) error) (bool, error) {
	if enabled, fixed := a.fixedFeature(feature); fixed {
		return enabled, nil
	}
	key := featureCacheKey{tenantID: tenantID, projectID: projectID, feature: feature}
	now := time.Now()
	a.featureMu.Lock()
	if entry, ok := a.featureCache[key]; ok && now.Before(entry.expiresAt) {
		a.featureMu.Unlock()
		return entry.enabled, nil
	}
	drops := a.featureDrops
	a.featureMu.Unlock()

	var enabled, found bool
	err := inTx(func(tx pgx.Tx) error {
		var err error
		enabled, found, err = readGrant(ctx, tx, tenantID, projectID, feature)
		return err
	})
	if err != nil {
		return false, err
	}
	if !found {
		enabled = featureDefault(feature)
	}
	a.storeFeatureCache(key, enabled, now, drops)
	return enabled, nil
}

// storeFeatureCache keeps a grant decision. drops is featureDrops from before
// the database read: if a drop ran after it, the decision can be the one from
// before the write, so it is not kept.
func (a *Authorizer) storeFeatureCache(key featureCacheKey, enabled bool, now time.Time, drops uint64) {
	a.featureMu.Lock()
	defer a.featureMu.Unlock()
	if a.featureDrops != drops {
		return
	}
	a.featureCache[key] = featureCacheEntry{
		enabled:   enabled,
		expiresAt: now.Add(a.featureTTL),
	}
}

// InvalidateFeatureGrants drops the cached grant decisions of a tenant. A
// write path calls it after it commits a feature_grants change, so the change
// takes effect at once on this process. Feature grants are not Casbin policy:
// ReloadPolicy does not refresh them.
func (a *Authorizer) InvalidateFeatureGrants(tenantID int64) {
	if a == nil {
		return
	}
	a.featureMu.Lock()
	defer a.featureMu.Unlock()
	a.featureDrops++
	for k := range a.featureCache {
		if k.tenantID == tenantID {
			delete(a.featureCache, k)
		}
	}
}

// SetControlPanelMembershipRole replaces a control panel user's tenant role.
func (a *Authorizer) SetControlPanelMembershipRole(userID, tenantID int64, membershipRole string) error {
	role, ok := ControlPanelMembershipRole(membershipRole)
	if !ok {
		return fmt.Errorf("rbac: unknown control panel membership role %q", membershipRole)
	}
	return a.setSubjectRole(ControlPanelSubject(userID), role, TenantDomain(tenantID))
}

// SetControlPanelMembershipRoleTx writes a control panel user's tenant role in tx.
func (a *Authorizer) SetControlPanelMembershipRoleTx(ctx context.Context, tx pgx.Tx, userID, tenantID int64, membershipRole string) error {
	role, ok := ControlPanelMembershipRole(membershipRole)
	if !ok {
		return fmt.Errorf("rbac: unknown control panel membership role %q", membershipRole)
	}
	return a.setSubjectRoleTx(ctx, tx, ControlPanelSubject(userID), role, TenantDomain(tenantID))
}

// GrantableControlPanelRole reports whether role is an à-la-carte control panel role a
// tenant owner may grant on top of a user's membership role. These coexist
// with the membership role rather than replacing it.
func GrantableControlPanelRole(role string) bool {
	switch role {
	case RoleFleetOperator:
		return true
	default:
		return false
	}
}

// AddControlPanelRole grants an à-la-carte control panel role to a user, alongside
// their membership role.
func (a *Authorizer) AddControlPanelRole(userID, tenantID int64, role string) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	if !GrantableControlPanelRole(role) {
		return fmt.Errorf("rbac: role %q is not grantable", role)
	}
	_, err := a.enforcer.AddGroupingPolicy(ControlPanelSubject(userID), role, TenantDomain(tenantID))
	return err
}

// RemoveControlPanelRole revokes a single à-la-carte control panel role from a user,
// leaving their membership role intact.
func (a *Authorizer) RemoveControlPanelRole(userID, tenantID int64, role string) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	if !GrantableControlPanelRole(role) {
		return fmt.Errorf("rbac: role %q is not grantable", role)
	}
	_, err := a.enforcer.RemoveFilteredNamedGroupingPolicy("g", 0, ControlPanelSubject(userID), role, TenantDomain(tenantID))
	return err
}

// AddControlPanelRoleTx grants an à-la-carte control panel role to a user in tx,
// alongside their membership role.
func (a *Authorizer) AddControlPanelRoleTx(ctx context.Context, tx pgx.Tx, userID, tenantID int64, role string) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	if !GrantableControlPanelRole(role) {
		return fmt.Errorf("rbac: role %q is not grantable", role)
	}
	return insertRule(ctx, tx, "g", []string{ControlPanelSubject(userID), role, TenantDomain(tenantID)})
}

// RemoveControlPanelRoleTx revokes a single à-la-carte control panel role from a user
// in tx, leaving their membership role intact.
func (a *Authorizer) RemoveControlPanelRoleTx(ctx context.Context, tx pgx.Tx, userID, tenantID int64, role string) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	if !GrantableControlPanelRole(role) {
		return fmt.Errorf("rbac: role %q is not grantable", role)
	}
	return removeFilteredRule(ctx, tx, "g", 0, ControlPanelSubject(userID), role, TenantDomain(tenantID))
}

// HasControlPanelRole reports whether a user holds an explicit role grant in a
// tenant. Reads the in-memory enforcer, so callers that just mutated policy
// should ReloadPolicy first.
func (a *Authorizer) HasControlPanelRole(userID, tenantID int64, role string) (bool, error) {
	if a == nil {
		return false, nil
	}
	rules, err := a.enforcer.GetFilteredNamedGroupingPolicy("g", 0, ControlPanelSubject(userID), role, TenantDomain(tenantID))
	if err != nil {
		return false, fmt.Errorf("rbac: get grouping policy: %w", err)
	}
	return len(rules) > 0, nil
}

// AddPlatformAdmin grants the global platform-admin role to a control panel user.
func (a *Authorizer) AddPlatformAdmin(userID int64) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	_, err := a.enforcer.AddGroupingPolicy(ControlPanelSubject(userID), RolePlatformAdmin, "*")
	return err
}

// AddPlatformAdminTx writes the global platform-admin role in tx.
func (a *Authorizer) AddPlatformAdminTx(ctx context.Context, tx pgx.Tx, userID int64) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	return insertRule(ctx, tx, "g", []string{ControlPanelSubject(userID), RolePlatformAdmin, "*"})
}

// RemovePlatformAdmin revokes the global platform-admin role from a control
// panel user. Callers that also maintain control_panel_users.is_platform_admin
// must flip the column in the same transaction (use the Tx variant).
func (a *Authorizer) RemovePlatformAdmin(userID int64) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	_, err := a.enforcer.RemoveFilteredNamedGroupingPolicy("g", 0, ControlPanelSubject(userID), RolePlatformAdmin, "*")
	return err
}

// RemovePlatformAdminTx revokes the global platform-admin role in tx.
func (a *Authorizer) RemovePlatformAdminTx(ctx context.Context, tx pgx.Tx, userID int64) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	return removeFilteredRule(ctx, tx, "g", 0, ControlPanelSubject(userID), RolePlatformAdmin, "*")
}

// AddAPIKeyRole replaces an API key's tenant role based on its key type.
func (a *Authorizer) AddAPIKeyRole(keyID, tenantID int64, keyType tenant.KeyType) error {
	role, ok := APIKeyRole(keyType)
	if !ok {
		return fmt.Errorf("rbac: unknown api key type %q", keyType)
	}
	return a.setSubjectRole(APIKeySubject(keyID), role, TenantDomain(tenantID))
}

// AddAPIKeyRoleTx writes an API key's tenant role in tx.
func (a *Authorizer) AddAPIKeyRoleTx(ctx context.Context, tx pgx.Tx, keyID, tenantID int64, keyType tenant.KeyType) error {
	role, ok := APIKeyRole(keyType)
	if !ok {
		return fmt.Errorf("rbac: unknown api key type %q", keyType)
	}
	return a.setSubjectRoleTx(ctx, tx, APIKeySubject(keyID), role, TenantDomain(tenantID))
}

// AddPlayerRole grants an explicit tenant role to a player.
func (a *Authorizer) AddPlayerRole(playerID, tenantID int64, role string) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	if !PlayerRole(role) {
		return fmt.Errorf("rbac: unknown player role %q", role)
	}
	_, err := a.enforcer.AddGroupingPolicy(PlayerSubject(playerID), role, TenantDomain(tenantID))
	return err
}

// AddPlayerRoleTx writes an explicit tenant role for a player in tx.
func (a *Authorizer) AddPlayerRoleTx(ctx context.Context, tx pgx.Tx, playerID, tenantID int64, role string) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	if !PlayerRole(role) {
		return fmt.Errorf("rbac: unknown player role %q", role)
	}
	return insertRule(ctx, tx, "g", []string{PlayerSubject(playerID), role, TenantDomain(tenantID)})
}

// RemoveControlPanelRoles removes a control panel user's tenant-scoped roles.
func (a *Authorizer) RemoveControlPanelRoles(userID, tenantID int64) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	_, err := a.enforcer.RemoveFilteredNamedGroupingPolicy("g", 0, ControlPanelSubject(userID), "", TenantDomain(tenantID))
	return err
}

// RemoveControlPanelRolesTx removes a control panel user's tenant-scoped roles in tx.
func (a *Authorizer) RemoveControlPanelRolesTx(ctx context.Context, tx pgx.Tx, userID, tenantID int64) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	return removeFilteredRule(ctx, tx, "g", 0, ControlPanelSubject(userID), "", TenantDomain(tenantID))
}

// RemoveAPIKeyRoles removes all roles for an API key.
func (a *Authorizer) RemoveAPIKeyRoles(keyID int64) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	_, err := a.enforcer.RemoveFilteredNamedGroupingPolicy("g", 0, APIKeySubject(keyID))
	return err
}

// RemoveAPIKeyRolesTx removes all roles for an API key in tx.
func (a *Authorizer) RemoveAPIKeyRolesTx(ctx context.Context, tx pgx.Tx, keyID int64) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	return removeFilteredRule(ctx, tx, "g", 0, APIKeySubject(keyID))
}

func (a *Authorizer) setSubjectRole(subject, role, domain string) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	existing, err := a.enforcer.GetFilteredNamedGroupingPolicy("g", 0, subject, "", domain)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		_, err := a.enforcer.AddGroupingPolicy(subject, role, domain)
		return err
	}
	_, err = a.enforcer.UpdateGroupingPolicy(existing[0], []string{subject, role, domain})
	if err != nil {
		return err
	}
	for _, duplicate := range existing[1:] {
		if _, err := a.enforcer.RemoveGroupingPolicy(ruleArgs(duplicate)...); err != nil {
			return err
		}
	}
	return nil
}

func ruleArgs(rule []string) []any {
	args := make([]any, len(rule))
	for i, v := range rule {
		args[i] = v
	}
	return args
}

func (a *Authorizer) setSubjectRoleTx(ctx context.Context, tx pgx.Tx, subject, role, domain string) error {
	if a == nil {
		return ErrAuthorizerUnavailable
	}
	if err := removeFilteredRule(ctx, tx, "g", 0, subject, "", domain); err != nil {
		return err
	}
	return insertRule(ctx, tx, "g", []string{subject, role, domain})
}

func (a *Authorizer) enforce(sub, dom, obj, act string) (bool, error) {
	allowed, err := a.enforcer.Enforce(sub, dom, obj, act)
	if err != nil {
		return false, fmt.Errorf("rbac: enforce %s %s %s %s: %w", sub, dom, obj, act, err)
	}
	return allowed, nil
}

// ControlPanelMembershipRole maps legacy control panel membership roles to Casbin roles.
func ControlPanelMembershipRole(role string) (string, bool) {
	switch role {
	case "owner":
		return RoleTenantOwner, true
	case "admin":
		return RoleTenantAdmin, true
	case "member":
		return RoleAnalyst, true
	default:
		return "", false
	}
}

// APIKeyRole maps API key types to Casbin roles.
func APIKeyRole(keyType tenant.KeyType) (string, bool) {
	switch keyType {
	case tenant.KeyTypePublishable:
		return RoleAPIClient, true
	case tenant.KeyTypeSecret:
		return RoleAPIServer, true
	default:
		return "", false
	}
}

// PlayerRole reports whether role is safe to grant to a player subject.
func PlayerRole(role string) bool {
	switch role {
	case RolePlayerStandard, RolePlayerVerified, RolePlayerBanned:
		return true
	default:
		return false
	}
}

// BackendFeature maps fleet backend names to feature gates. Each backend is a
// plugin, also the Agones plugin (plugin:agones).
func BackendFeature(backend string) (Feature, bool) {
	switch {
	case backend == "plugin" || strings.HasPrefix(backend, "plugin:"):
		return FeatureFleetPluginBackend, true
	default:
		return "", false
	}
}

// TenantDomain returns the Casbin domain for a tenant id.
func TenantDomain(tenantID int64) string {
	return "tenant:" + strconv.FormatInt(tenantID, 10)
}

// ControlPanelSubject returns the Casbin subject for a control panel user.
func ControlPanelSubject(userID int64) string {
	return "control_panel:user:" + strconv.FormatInt(userID, 10)
}

// APIKeySubject returns the Casbin subject for an API key.
func APIKeySubject(keyID int64) string {
	return "api_key:" + strconv.FormatInt(keyID, 10)
}

// PlayerSubject returns the Casbin subject for a player.
func PlayerSubject(playerID int64) string {
	return "player:" + strconv.FormatInt(playerID, 10)
}

// ProjectPlayersObject returns the project players object name.
func ProjectPlayersObject(projectID int64) string {
	return projectObject(projectID, "players")
}

// ProjectConfigObject returns the project config object name.
func ProjectConfigObject(projectID int64) string {
	return projectObject(projectID, "config")
}

// ProjectFleetObject returns the project fleet object name.
func ProjectFleetObject(projectID int64) string {
	return projectObject(projectID, "fleet")
}

// ProjectAllocationObject returns the project allocation object name.
func ProjectAllocationObject(projectID int64) string {
	return projectObject(projectID, "allocation")
}

// ProjectMatchmakerObject returns the project matchmaker object name.
func ProjectMatchmakerObject(projectID int64) string {
	return projectObject(projectID, "matchmaker")
}

// ProjectRelayObject returns the project relay object name.
func ProjectRelayObject(projectID int64) string {
	return projectObject(projectID, "relay")
}

// ProjectDedicatedMatchmakingObject returns the project dedicated-matchmaking object name.
func ProjectDedicatedMatchmakingObject(projectID int64) string {
	return projectObject(projectID, "matchmaking:dedicated")
}

// ProjectLeaderboardObject returns the project leaderboard object name used to
// gate control panel leaderboard management (distinct from the bare "leaderboard"
// object the player/secret-key APIs read and submit against).
func ProjectLeaderboardObject(projectID int64) string {
	return projectObject(projectID, "leaderboard")
}

// ProjectFleetConnectionObject returns the project fleet connection object
// name. The glob project:*:fleet does not match it.
func ProjectFleetConnectionObject(projectID int64) string {
	return projectObject(projectID, "fleet_connection")
}

func projectObject(projectID int64, suffix string) string {
	return "project:" + strconv.FormatInt(projectID, 10) + ":" + suffix
}
