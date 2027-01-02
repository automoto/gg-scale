// Package managementtoken authenticates management tokens (ggm_...). A token
// is its own principal for one Game Project, used by the /v1/project API and
// by the /mcp endpoint. The person who created it is an upper limit on what
// it can do, checked on each request, never a source of rights.
package managementtoken

import (
	"slices"
	"time"

	"github.com/automoto/gg-scale/internal/rbac"
)

// TokenPrefix starts each management token value.
const TokenPrefix = "ggm_"

// Scopes. A scope is <resource>:<action>.
const (
	ScopeConfigRead        = "config:read"
	ScopeConfigWrite       = "config:write"
	ScopeOriginsWrite      = "origins:write"
	ScopeLeaderboardsRead  = "leaderboards:read"
	ScopeLeaderboardsWrite = "leaderboards:write"
	ScopeKeysRead          = "keys:read"
	ScopeKeysCreate        = "keys:create"
	ScopeKeysWrite         = "keys:write"
	ScopeKeysRevoke        = "keys:revoke"
	ScopeKeysSecret        = "keys:secret"
	ScopeSteamWrite        = "steam:write"
	ScopeMatchmakingRead   = "matchmaking:read"
	ScopePlayersRead       = "players:read"
	ScopePlayersPII        = "players:pii"
	ScopePlayersWrite      = "players:write"
	ScopePlayersInvite     = "players:invite"
	ScopeLimitsRead        = "limits:read"
	ScopeLimitsWrite       = "limits:write"
	ScopeFleetRead         = "fleet:read"
	ScopeFleetWrite        = "fleet:write"
	ScopeAllocationsWrite  = "allocations:write"
	// ScopeFleetConnectionsRead lists the fleet connections of the project
	// and reads their health. No operation writes a connection with it.
	ScopeFleetConnectionsRead = "fleet_connections:read"
	// ScopeFleetConnectionsTest runs the test of a saved connection. The
	// test sends the stored credentials to the backend, stores the health,
	// and uses the test budget of the project. It does not need the read
	// scope, and the read scope does not give it.
	ScopeFleetConnectionsTest = "fleet_connections:test"
)

// Scope classes.
const (
	// ClassNormal is a scope for reversible, project-level operations that
	// return no secret. It can be in a preset.
	ClassNormal = 1
	// ClassRisky is an opt-in scope: its operations cannot be undone, return
	// or write a secret, send a stored secret to an outside service, or send
	// email. It is never in a preset.
	ClassRisky = 2
)

// ScopePair is a scope, its class, the Casbin pair that guards it, and the
// token page row it belongs to.
type ScopePair struct {
	Scope    string
	Class    int
	Pair     func(projectID int64) string
	Action   string
	Resource string
	// Label is the sentence of the scope's box on the token page. Only a
	// risky scope has one.
	Label string
	// Needs is a scope that the token must also have. The token page and
	// the server refuse the scope without it.
	Needs string
	// NeedsOnRequest is one more scope that the token must have. The token
	// page refuses the scope without it, as for Needs, and each request
	// that uses the scope is refused without it too.
	NeedsOnRequest string
	// Noun names the scope in the text "Needs access to <Noun>" when it is
	// the NeedsOnRequest of another scope.
	Noun string
}

func projectObject(int64) string { return rbac.ObjectProject }

// Scopes lists each scope with the Casbin pair the creator must pass to
// grant it. The dashboard offers only the scopes the person passes. No role
// has a read pair on the project config or leaderboard objects, so their
// read scopes use (project, manage), the check of the dashboard pages. The
// players pages are open to (project, manage), and the roles that have it
// (tenant_admin and up) all have (players, manage) but only some have
// (players, read), so the player scopes use (players, manage): a pair that
// is not weaker than the pages and that each such role passes. The fleet
// pages check (fleet, read), so fleet:read uses it. The allocation reads
// also check their own pair, (allocation, read), on each request. The
// allocations:write scope uses the allocate pair; stopping a server also
// checks (allocation, deallocate) on each request. The fleet connection
// pages check (fleet_connection, read), which the fleet glob does not
// match, so fleet_connections:read uses it. The test on the connection page
// checks (fleet_connection, manage), so fleet_connections:test uses it. The key
// write scopes use the publishable key pair; each request also checks the
// pair of the target key's type, so a secret key needs the secret key pair.
var Scopes = []ScopePair{
	{Scope: ScopeConfigRead, Class: ClassNormal, Pair: projectObject, Action: rbac.ActionManage, Resource: "config"},
	{Scope: ScopeConfigWrite, Class: ClassNormal, Pair: rbac.ProjectConfigObject, Action: rbac.ActionUpdate, Resource: "config"},
	{Scope: ScopeOriginsWrite, Class: ClassNormal, Pair: rbac.ProjectConfigObject, Action: rbac.ActionUpdate, Resource: "config"},
	{Scope: ScopeLeaderboardsRead, Class: ClassNormal, Pair: projectObject, Action: rbac.ActionManage, Resource: "leaderboards"},
	{Scope: ScopeLeaderboardsWrite, Class: ClassNormal, Pair: rbac.ProjectLeaderboardObject, Action: rbac.ActionManage, Resource: "leaderboards"},
	{Scope: ScopeKeysRead, Class: ClassNormal, Pair: projectObject, Action: rbac.ActionManage, Resource: "keys"},
	{Scope: ScopeKeysCreate, Class: ClassNormal, Pair: func(int64) string { return rbac.ObjectAPIKeyPublic }, Action: rbac.ActionManage, Resource: "keys"},
	{Scope: ScopeKeysWrite, Class: ClassNormal, Pair: func(int64) string { return rbac.ObjectAPIKeyPublic }, Action: rbac.ActionManage, Resource: "keys"},
	{
		Scope: ScopeKeysRevoke, Class: ClassRisky, Pair: func(int64) string { return rbac.ObjectAPIKeyPublic }, Action: rbac.ActionManage, Resource: "keys",
		Label: "Revoke API keys. Cannot be undone; a game that uses the key stops.", Needs: ScopeKeysRead,
	},
	{
		Scope: ScopeKeysSecret, Class: ClassRisky, Pair: func(int64) string { return rbac.ObjectAPIKeySecret }, Action: rbac.ActionManage, Resource: "keys",
		Label: "Create secret API keys. The key value is returned to the token user.",
	},
	{
		Scope: ScopeSteamWrite, Class: ClassRisky, Pair: rbac.ProjectConfigObject, Action: rbac.ActionUpdate, Resource: "config",
		Label: "Change the Steam Web API key. The old key is lost.",
	},
	{Scope: ScopeMatchmakingRead, Class: ClassNormal, Pair: rbac.ProjectMatchmakerObject, Action: rbac.ActionRead, Resource: "matchmaking"},
	{Scope: ScopePlayersRead, Class: ClassNormal, Pair: rbac.ProjectPlayersObject, Action: rbac.ActionManage, Resource: "players"},
	{
		Scope: ScopePlayersPII, Class: ClassRisky, Pair: rbac.ProjectPlayersObject, Action: rbac.ActionManage, Resource: "players",
		Label: "See player email and display name. They go into agent logs and to the AI model provider.", Needs: ScopePlayersRead,
		Noun: "player email and display name",
	},
	{
		Scope: ScopePlayersWrite, Class: ClassRisky, Pair: rbac.ProjectPlayersObject, Action: rbac.ActionManage, Resource: "players",
		Label: "Disable players and request or cancel player deletion. A deleted player's data is lost after the grace period.",
		Needs: ScopePlayersRead,
	},
	{
		Scope: ScopePlayersInvite, Class: ClassRisky, Pair: rbac.ProjectPlayersObject, Action: rbac.ActionManage, Resource: "players",
		Label: "Invite and link players. Sends email.", Needs: ScopePlayersRead,
		// Two answers tell whether an address belongs to the project: the
		// link 409 when another player has the address ("taken"), and the
		// invite or link 409 when an invite for it is open ("pending").
		NeedsOnRequest: ScopePlayersPII,
	},
	{Scope: ScopeLimitsRead, Class: ClassNormal, Pair: projectObject, Action: rbac.ActionManage, Resource: "limits"},
	{Scope: ScopeLimitsWrite, Class: ClassNormal, Pair: projectObject, Action: rbac.ActionManage, Resource: "limits"},
	{Scope: ScopeFleetRead, Class: ClassNormal, Pair: rbac.ProjectFleetObject, Action: rbac.ActionRead, Resource: "fleets"},
	{Scope: ScopeFleetWrite, Class: ClassNormal, Pair: rbac.ProjectFleetObject, Action: rbac.ActionManage, Resource: "fleets"},
	{
		Scope: ScopeAllocationsWrite, Class: ClassRisky, Pair: rbac.ProjectAllocationObject, Action: rbac.ActionAllocate, Resource: "fleets",
		Label: "Start and stop game servers. Stopping ends a live match.", Needs: ScopeFleetRead,
	},
	{Scope: ScopeFleetConnectionsRead, Class: ClassNormal, Pair: rbac.ProjectFleetConnectionObject, Action: rbac.ActionRead, Resource: "fleet_connections"},
	{
		Scope: ScopeFleetConnectionsTest, Class: ClassRisky, Pair: rbac.ProjectFleetConnectionObject, Action: rbac.ActionManage, Resource: "fleet_connections",
		Label: "Test saved fleet connections. The test sends the stored credentials to the backend, stores the result as the health, and uses the test budget of the Game Project.",
	},
}

// Resource is one row of the access table on the token page.
type Resource struct {
	// Name is the row key: the form field is access_<Name>.
	Name  string
	Label string
	// Noun names the row in the text "Needs read access to <Noun>". The
	// Label is used when it is empty.
	Noun string
	// Read is the scope that "Read" gives.
	Read string
	// Feature, when set, is the feature grant the row needs. Its server
	// switch is needed too.
	Feature rbac.Feature
}

// Resources lists the token page rows in page order.
var Resources = []Resource{
	{Name: "config", Label: "Remote config and origins", Read: ScopeConfigRead},
	{Name: "leaderboards", Label: "Leaderboards", Read: ScopeLeaderboardsRead},
	{Name: "keys", Label: "API keys", Read: ScopeKeysRead},
	{Name: "matchmaking", Label: "Matchmaking", Read: ScopeMatchmakingRead},
	{Name: "players", Label: "Players (IDs and status)", Noun: "Players", Read: ScopePlayersRead},
	{Name: "limits", Label: "Project limits", Read: ScopeLimitsRead},
	{Name: "fleets", Label: "Fleets", Read: ScopeFleetRead, Feature: rbac.FeatureDedicatedServers},
	// Each request also needs the dedicated_servers grant; the token page
	// gates the row, and the box of fleet_connections:test, on both grants.
	{Name: "fleet_connections", Label: "Fleet connections", Read: ScopeFleetConnectionsRead, Feature: rbac.FeatureFleetConnections},
}

// WriteScopes returns the normal-class scopes of the row other than its read
// scope: the scopes that "Read and write" adds.
func (r Resource) WriteScopes() []string {
	var out []string
	for _, s := range Scopes {
		if s.Resource == r.Name && s.Class == ClassNormal && s.Scope != r.Read {
			out = append(out, s.Scope)
		}
	}
	return out
}

// ReadScopes returns the read scope of each row.
func ReadScopes() []string {
	out := make([]string, 0, len(Resources))
	for _, r := range Resources {
		out = append(out, r.Read)
	}
	return out
}

// Scope returns the entry of Scopes for scope.
func Scope(scope string) (ScopePair, bool) {
	i := slices.IndexFunc(Scopes, func(s ScopePair) bool { return s.Scope == scope })
	if i < 0 {
		return ScopePair{}, false
	}
	return Scopes[i], true
}

// ScopeNames returns the name of each scope in Scopes.
func ScopeNames() []string {
	out := make([]string, 0, len(Scopes))
	for _, s := range Scopes {
		out = append(out, s.Scope)
	}
	return out
}

// AllowedScopes returns the scopes whose pair the creator passes now. It
// skips a scope that is not in Scopes, and a scope whose NeedsOnRequest is
// not in the result, because each request with it is refused. Every caller
// that asks what a creator may still use goes through it, so they use the
// same check.
func AllowedScopes(authz *rbac.Authorizer, creatorID, tenantID, projectID int64, scopes []string) ([]string, error) {
	passed := []string{}
	for _, name := range scopes {
		sp, ok := Scope(name)
		if !ok {
			continue
		}
		allowed, err := authz.CanControlPanel(creatorID, tenantID, sp.Pair(projectID), sp.Action)
		if err != nil {
			return nil, err
		}
		if allowed {
			passed = append(passed, name)
		}
	}
	missing := MissingRequestScopes(passed)
	out := []string{}
	for _, name := range passed {
		if !slices.ContainsFunc(missing, func(s ScopePair) bool { return s.Scope == name }) {
			out = append(out, name)
		}
	}
	return out, nil
}

// MissingRequestScopes returns the entry of each scope in scopes whose
// NeedsOnRequest is not in scopes.
func MissingRequestScopes(scopes []string) []ScopePair {
	var out []ScopePair
	for _, name := range scopes {
		sp, ok := Scope(name)
		if ok && sp.NeedsOnRequest != "" && !slices.Contains(scopes, sp.NeedsOnRequest) {
			out = append(out, sp)
		}
	}
	return out
}

// Principal is the authenticated token. It holds no dashboard session.
type Principal struct {
	TokenID         int64
	TenantID        int64
	ProjectID       int64
	CreatedByUserID int64
	Label           string
	Scopes          []string
	ExpiresAt       time.Time
}

// HasScope reports whether the token has scope.
func (p Principal) HasScope(scope string) bool {
	return slices.Contains(p.Scopes, scope)
}
