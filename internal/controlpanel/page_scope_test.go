package controlpanel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/webutil"
)

func TestProjectIDFromRoutePath(t *testing.T) {
	tests := []struct {
		path string
		want int64
	}{
		{"/projects/4/settings", 4},
		{"/projects/4", 4},
		{"/projects/new", 0},
		{"/projects", 0},
		{"/projects/0/settings", 0},
		{"/projects/-3/settings", 0},
		{"/rate-limits/projects/4/invites", 0},
		{"/settings", 0},
		{"", 0},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			assert.Equal(t, tt.want, projectIDFromRoutePath(tt.path))
		})
	}
}

func TestPageScopeIDs_should_read_ids_through_the_tenant_route(t *testing.T) {
	tests := []struct {
		url  string
		want [2]int64
	}{
		{"/tenants/7/projects/4/settings", [2]int64{7, 4}},
		{"/tenants/7/settings", [2]int64{7, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			var got [2]int64
			noop := func(http.ResponseWriter, *http.Request) {}
			r := chi.NewRouter()
			r.Route("/tenants/{tenantID}", func(r chi.Router) {
				r.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						got[0], got[1] = pageScopeIDs(req)
						next.ServeHTTP(w, req)
					})
				})
				r.Get("/projects/{projectID}/settings", noop)
				r.Get("/settings", noop)
			})

			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, tt.url, nil))

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPageScopeFromContext_should_return_zero_without_scope(t *testing.T) {
	assert.Equal(t, pageScope{}, pageScopeFromContext(context.Background()))
}

func TestPageScopeFromContext_should_load_names_only_when_read_and_only_once(t *testing.T) {
	calls := 0
	ctx := withPageScopeLoader(context.Background(), func() pageScope {
		calls++
		return pageScope{TenantID: 7, TenantName: "Acme Games"}
	})
	assert.Equal(t, 0, calls, "a request that draws no breadcrumb must not run the lookup")

	first := pageScopeFromContext(ctx)
	second := pageScopeFromContext(ctx)

	assert.Equal(t, []any{1, "Acme Games", "Acme Games"}, []any{calls, first.TenantName, second.TenantName})
}

// renderProjectPageAs renders the players page of tenant 1 project 2 through
// loadPageScope, as a member with the given tenant role, and returns the
// desktop sidebar.
func renderProjectPageAs(t *testing.T, role string, fleetOn bool) string {
	t.Helper()
	auth, err := rbac.NewMemoryAuthorizer()
	require.NoError(t, err)
	require.NoError(t, auth.SetControlPanelMembershipRole(5, 1, role))
	h := &Handler{rbac: auth, cfg: Config{FleetEnabled: fleetOn}}
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("tenantID", "1")
	rctx.RoutePath = "/projects/2/players"
	ctx := context.WithValue(context.Background(), chi.RouteCtxKey, rctx)
	ctx = h.sessionContext(ctx, controlPanelSession{User: controlPanelUser{ID: 5, Email: "member@example.com"}})
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webutil.Render(r, w, PlayersPage(PlayersView{TenantID: 1, ProjectID: 2}))
	})
	rr := httptest.NewRecorder()

	h.loadPageScope(page).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))

	_, sidebar, ok := strings.Cut(rr.Body.String(), `<nav class="sidebar"`)
	require.True(t, ok, "missing sidebar")
	return sidebar
}

func fleetLinks(sidebar string) []string {
	var got []string
	for _, label := range []string{"Fleets", "Allocations", "Matchmaker"} {
		if strings.Contains(sidebar, ">"+label+"</a>") {
			got = append(got, label)
		}
	}
	return got
}

func TestSidebar_should_show_only_the_fleet_links_the_member_can_read(t *testing.T) {
	cases := []struct {
		name    string
		role    string
		fleetOn bool
		want    []string
	}{
		{"should_show_only_matchmaker_to_a_tenant_admin", "admin", true, []string{"Matchmaker"}},
		{"should_show_all_fleet_links_to_an_owner", "owner", true, []string{"Fleets", "Allocations", "Matchmaker"}},
		{"should_show_no_fleet_links_when_fleet_is_off", "owner", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sidebar := renderProjectPageAs(t, tc.role, tc.fleetOn)

			assert.Equal(t, tc.want, fleetLinks(sidebar))
		})
	}
}
