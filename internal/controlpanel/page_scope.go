package controlpanel

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/rbac"
)

const pageScopeContextKey contextKey = "control-panel-page-scope"

// pageScope holds the names shown in the page breadcrumb and the sidebar.
// Empty fields mean the name is not known.
type pageScope struct {
	TenantID    int64
	TenantName  string
	ProjectID   int64
	ProjectName string
	// FleetRead, AllocationRead and MatchmakerRead say whether the member may
	// open the project's fleet pages, so the sidebar links only to those.
	FleetRead      bool
	AllocationRead bool
	MatchmakerRead bool
}

func withPageScope(ctx context.Context, s pageScope) context.Context {
	return withPageScopeLoader(ctx, func() pageScope { return s })
}

// withPageScopeLoader stores a loader that runs the first time a page reads
// the scope. Redirects and fragments never read it, so they skip the lookup.
// Every full page under a tenant route reads it for the sidebar.
func withPageScopeLoader(ctx context.Context, load func() pageScope) context.Context {
	return context.WithValue(ctx, pageScopeContextKey, sync.OnceValue(load))
}

func pageScopeFromContext(ctx context.Context) pageScope {
	load, ok := ctx.Value(pageScopeContextKey).(func() pageScope)
	if !ok {
		return pageScope{}
	}
	return load()
}

// projectIDFromRoutePath returns the project ID when the path starts with
// /projects/{id}. Any other path gives 0.
func projectIDFromRoutePath(routePath string) int64 {
	rest, ok := strings.CutPrefix(routePath, "/projects/")
	if !ok {
		return 0
	}
	segment, _, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(segment, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// pageScopeIDs reads the IDs inside the tenant route group. Middleware runs
// before chi matches {projectID}, so the project ID comes from the route path.
func pageScopeIDs(r *http.Request) (tenantID, projectID int64) {
	tenantID, _ = strconv.ParseInt(chi.URLParam(r, "tenantID"), 10, 64)
	if tenantID <= 0 {
		return 0, 0
	}
	if rc := chi.RouteContext(r.Context()); rc != nil {
		projectID = projectIDFromRoutePath(rc.RoutePath)
	}
	return tenantID, projectID
}

// loadPageScope gives the request a loader for the names that feed the page
// breadcrumb and the sidebar. The lookup runs only when a page draws them.
func (h *Handler) loadPageScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID, projectID := pageScopeIDs(r)
		if tenantID == 0 {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		load := func() pageScope {
			var scope pageScope
			if h.pool != nil {
				scope = h.lookupPageScope(ctx, tenantID, projectID)
			}
			if h.cfg.FleetEnabled && projectID > 0 {
				scope.FleetRead = h.canRead(ctx, tenantID, rbac.ProjectFleetObject(projectID))
				scope.AllocationRead = h.canRead(ctx, tenantID, rbac.ProjectAllocationObject(projectID))
				scope.MatchmakerRead = h.canRead(ctx, tenantID, rbac.ProjectMatchmakerObject(projectID))
			}
			return scope
		}
		next.ServeHTTP(w, r.WithContext(withPageScopeLoader(ctx, load)))
	})
}

// canRead reports whether the signed-in member may read obj in the tenant,
// with the same check as the page's route guard. A failed check is logged and
// gives false, so the page still renders without the link.
func (h *Handler) canRead(ctx context.Context, tenantID int64, obj string) bool {
	session, ok := sessionFromContext(ctx)
	if !ok || h.rbac == nil {
		return false
	}
	allowed, err := h.rbac.CanControlPanel(session.User.ID, tenantID, obj, rbac.ActionRead)
	if err != nil {
		slog.WarnContext(ctx, "nav permission check failed", "err", err, "object", obj)
		return false
	}
	return allowed
}

// projectFleetReads says per project whether the member may read the fleet
// and allocation pages. Both maps are empty when the fleet switch is off.
func (h *Handler) projectFleetReads(ctx context.Context, tenantID int64, projects []ProjectOption) (fleet, allocation map[int64]bool) {
	fleet = map[int64]bool{}
	allocation = map[int64]bool{}
	if !h.cfg.FleetEnabled {
		return fleet, allocation
	}
	for _, p := range projects {
		fleet[p.ID] = h.canRead(ctx, tenantID, rbac.ProjectFleetObject(p.ID))
		allocation[p.ID] = h.canRead(ctx, tenantID, rbac.ProjectAllocationObject(p.ID))
	}
	return fleet, allocation
}

// lookupPageScope reads the names. It runs in the tenant's RLS scope, like
// the page handlers, so the project row is visible to the app role. A failed
// lookup is logged and gives no names, so the page still renders.
func (h *Handler) lookupPageScope(ctx context.Context, tenantID, projectID int64) pageScope {
	var names sqlcgen.GetPageScopeNamesRow
	err := h.pool.Q(db.WithTenant(ctx, tenantID), func(tx pgx.Tx) error {
		var err error
		names, err = sqlcgen.New(tx).GetPageScopeNames(ctx, sqlcgen.GetPageScopeNamesParams{
			ProjectID: projectID,
			TenantID:  tenantID,
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return pageScope{}
	}
	if err != nil {
		slog.WarnContext(ctx, "page scope load failed", "err", err)
		return pageScope{}
	}
	scope := pageScope{TenantID: tenantID, TenantName: names.TenantName}
	if names.ProjectName != nil {
		scope.ProjectID = projectID
		scope.ProjectName = *names.ProjectName
	}
	return scope
}
