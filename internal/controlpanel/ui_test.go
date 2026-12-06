package controlpanel

import (
	"bytes"
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmptyListText(t *testing.T) {
	tests := []struct {
		name   string
		search string
		page   int
		want   string
	}{
		{"should_say_none_yet_without_a_search", "", 1, "No players yet."},
		{"should_name_the_search_without_a_match", "zzzz", 1, "No players match “zzzz”."},
		{"should_not_claim_there_is_no_data_past_the_last_page", "", 3, "No players on this page."},
		{"should_not_claim_there_is_no_match_past_the_last_page", "kim", 3, "No players on this page."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, emptyListText("players", tt.search, tt.page))
		})
	}
}

func TestSearchPages_should_name_the_search_when_nothing_matches(t *testing.T) {
	tests := map[string]templ.Component{
		"players":         PlayersPage(PlayersView{TenantID: 1, ProjectID: 2, Search: "zzzz", Page: 1}),
		"users":           PlatformUsersPage(PlatformUsersView{Search: "zzzz", Page: 1}),
		"player accounts": PlayerAccountsPage(PlayerAccountsView{Search: "zzzz"}),
	}
	for name, page := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, renderToString(t, page), "match “zzzz”.")
		})
	}
}

func TestPagerView_next(t *testing.T) {
	tests := []struct {
		name  string
		pager pagerView
		want  string
	}{
		{"should_be_empty_on_the_last_page", pagerView{Base: "/p", Page: 2}, ""},
		{"should_link_the_next_page", pagerView{Base: "/p", Page: 2, HasNext: true}, "/p?page=3"},
		{"should_keep_and_escape_the_filter", pagerView{Base: "/p", Page: 1, HasNext: true, Filter: url.Values{"q": {"a&b"}}}, "/p?page=2&q=a%26b"},
		{"should_stop_at_the_page_limit", pagerView{Base: "/p", Page: maxControlPanelPage, HasNext: true}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.pager.next())
		})
	}
}

func TestPagerView_previous_should_be_empty_on_the_first_page(t *testing.T) {
	assert.Equal(t, []string{"", "/p?page=1"}, []string{pagerView{Base: "/p", Page: 1}.previous(), pagerView{Base: "/p", Page: 2}.previous()})
}

func TestPagedLists_should_link_the_next_page(t *testing.T) {
	tests := map[string]struct {
		page templ.Component
		want string
	}{
		"players": {
			PlayersPage(PlayersView{TenantID: 1, ProjectID: 2, Search: "kim", Page: 1, HasNext: true, Total: 26, Players: []PlayerView{{ID: 3}}}),
			`href="/v1/control-panel/tenants/1/projects/2/players?page=2&amp;q=kim"`,
		},
		"users": {
			PlatformUsersPage(PlatformUsersView{Page: 1, HasNext: true, Total: 26, Users: []UserView{{ID: 3}}}),
			`href="/v1/control-panel/admin/users?page=2"`,
		},
		"allocations": {
			FleetTableFragment(FleetView{TenantID: 1, ProjectID: 2, IncludeTerminal: true, Page: 1, HasNext: true, Total: 26, Allocations: []AllocationView{{ID: 3}}}),
			`href="/v1/control-panel/tenants/1/projects/2/allocations?all=1&amp;page=2"`,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, renderToString(t, tt.page), tt.want)
		})
	}
}

// With a next page, the total is only what the query saw so far.
func TestFleetTableFragment_should_not_show_a_lower_bound_as_the_total(t *testing.T) {
	html := renderToString(t, FleetTableFragment(FleetView{Page: 1, HasNext: true, Total: 26, Allocations: []AllocationView{{ID: 3}}}))

	assert.Contains(t, html, "of at least 26.")
}

func TestPlayersPage_should_link_back_from_a_page_past_the_end(t *testing.T) {
	html := renderToString(t, PlayersPage(PlayersView{TenantID: 1, ProjectID: 2, Page: 3, HasPrev: true}))

	assert.Contains(t, html, `/players?page=2"`)
}

func TestRowRange_should_count_from_the_first_row_of_the_page(t *testing.T) {
	assert.Equal(t, "26 to 50 of at least 51", rowRange(2, 25, 25, 51, true))
}

func TestPlayerAccountsPage_should_say_when_the_list_is_cut(t *testing.T) {
	accounts := []PlayerAccountView{{ID: "a", Email: "a@example.com"}}

	cut := renderToString(t, PlayerAccountsPage(PlayerAccountsView{Accounts: accounts, HasMore: true}))
	whole := renderToString(t, PlayerAccountsPage(PlayerAccountsView{Accounts: accounts}))

	const note = "Search to find other accounts."
	assert.Equal(t, []bool{true, false}, []bool{strings.Contains(cut, note), strings.Contains(whole, note)})
}

func TestStatusBadgeClass(t *testing.T) {
	want := map[string]string{
		"active": "badge badge-active", "ready": "badge badge-active", "allocated": "badge badge-active",
		"matched": "badge badge-active", "approved": "badge badge-active",
		"failed": "badge badge-warning", "denied": "badge badge-warning",
		"queued": "badge", "pending": "badge", "shutdown": "badge",
	}
	for status, class := range want {
		assert.Equal(t, class, statusBadgeClass(status), status)
	}
}

func TestPlayersPage_should_use_the_same_colors_as_the_account_pages(t *testing.T) {
	now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	html := renderToString(t, PlayersPage(PlayersView{Page: 1, Players: []PlayerView{{ID: 1, Email: "a@example.com", EmailVerifiedAt: now}}}))

	assert.Contains(t, html, `<span class="badge badge-active">active</span> <span class="badge badge-active">verified</span>`)
}

func TestHelpPage_should_keep_the_line_breaks_of_the_diagram(t *testing.T) {
	html := renderToString(t, HelpPage(HelpView{}))
	_, rest, _ := strings.Cut(html, `<pre class="flow-diagram">`)
	diagram, _, _ := strings.Cut(rest, "</pre>")

	assert.Equal(t, 7, strings.Count(diagram, "\n"))
}

func TestHelpPage_should_link_the_new_tenant_page_only_for_platform_admins(t *testing.T) {
	h := &Handler{}
	render := func(admin bool) bool {
		ctx := h.sessionContext(context.Background(), controlPanelSession{User: controlPanelUser{IsPlatformAdmin: admin}})
		var buf bytes.Buffer
		require.NoError(t, HelpPage(HelpView{}).Render(ctx, &buf))
		return strings.Contains(buf.String(), `href="/v1/control-panel/tenants/new"`)
	}

	assert.Equal(t, []bool{true, false}, []bool{render(true), render(false)})
}

func TestFleetPages_should_show_the_same_message_without_a_backend(t *testing.T) {
	tests := map[string]templ.Component{
		"fleets":          FleetsListPage(FleetsListView{TenantID: 1, ProjectID: 2}),
		"allocations":     FleetPage(FleetView{TenantID: 1, ProjectID: 2}),
		"manual allocate": NewFleetAllocationPage(NewAllocationView{TenantID: 1, ProjectID: 2}),
		"detail":          NoFleetBackendPage(NoFleetBackendView{TenantID: 1, ProjectID: 2}),
	}
	message := renderToString(t, noFleetBackend())
	for name, page := range tests {
		t.Run(name, func(t *testing.T) {
			html := renderToString(t, page)

			assert.Equal(t, []bool{true, false}, []bool{strings.Contains(html, message), strings.Contains(html, "<code></code>")})
		})
	}
}

func TestKeyReveals_should_have_one_warning_and_a_copy_button(t *testing.T) {
	key := SignupSuccessView{TenantID: 7, APIKeyID: 9, APIKey: "secret"}
	tests := map[string]templ.Component{
		"new tenant": SignupSuccessPage(key),
		"new key":    APIKeyCreatedPage(key, "a@example.com", "tok"),
		"new token":  ManagementTokensPage(ManagementTokensView{NewToken: "secret"}),
	}
	for name, page := range tests {
		t.Run(name, func(t *testing.T) {
			html := renderToString(t, page)

			assert.Equal(t, []int{1, 1}, []int{strings.Count(html, "It will not be shown again."), strings.Count(html, "data-copy")})
		})
	}
}

func TestPages_should_use_the_sidebar_name_as_title(t *testing.T) {
	tests := map[string]templ.Component{
		"Limits":                  RateLimitsPage(RateLimitsView{TenantID: 1}),
		"Account Tenant settings": TenantSettingsPage(TenantSettingsView{TenantID: 1}),
		"Game Project settings":   ProjectSettingsPage(ProjectSettingsView{TenantID: 1, ProjectID: 2}),
		"Fleets":                  FleetsListPage(FleetsListView{TenantID: 1, ProjectID: 2}),
		"Allocations":             FleetPage(FleetView{TenantID: 1, ProjectID: 2}),
		"Matchmaker":              MatchmakerQueuePage(MatchmakerQueueView{TenantID: 1, ProjectID: 2}),
	}
	for name, page := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := withPageScope(context.Background(), pageScope{FleetRead: true, AllocationRead: true, MatchmakerRead: true})
			var buf bytes.Buffer
			require.NoError(t, page.Render(ctx, &buf))

			assert.Contains(t, buf.String(), `aria-current="page">`+name+`</a>`)
			assert.Contains(t, buf.String(), `<h1>`+name+`</h1>`)
		})
	}
}

func TestProjectSettingsPage_should_show_only_the_open_tab(t *testing.T) {
	forms := map[settingsTab]string{
		settingsTabGeneral:      `/invites"`,
		settingsTabRemoteConfig: `/config"`,
		settingsTabOrigins:      `/allowed-origins"`,
		settingsTabSteam:        `/steam-auth"`,
	}
	for tab := range forms {
		t.Run("tab "+string(tab), func(t *testing.T) {
			html := renderToString(t, ProjectSettingsPage(ProjectSettingsView{TenantID: 1, ProjectID: 2, Tab: tab}))

			for other, action := range forms {
				assert.Equal(t, other == tab, strings.Contains(html, action), "form %s", action)
			}
		})
	}
}

func TestTenantSettingsPage_should_show_only_the_open_tab(t *testing.T) {
	forms := map[settingsTab]string{
		settingsTabGeneral:     `/settings/disable"`,
		settingsTabCustomToken: `name="custom_token_public_key"`,
		settingsTabPlan:        `/settings/change-requests"`,
	}
	for tab := range forms {
		t.Run("tab "+string(tab), func(t *testing.T) {
			html := renderToString(t, TenantSettingsPage(TenantSettingsView{TenantID: 1, Tab: tab}))

			for other, marker := range forms {
				assert.Equal(t, other == tab, strings.Contains(html, marker), "marker %s", marker)
			}
		})
	}
}

func TestProjectSettingsTabs_should_link_management_tokens_only_when_enabled(t *testing.T) {
	render := func(enabled bool) bool {
		html := renderToString(t, ProjectSettingsPage(ProjectSettingsView{TenantID: 1, ProjectID: 2, ManagementAPIEnabled: enabled}))
		return strings.Contains(html, `/projects/2/management-tokens"`)
	}

	assert.Equal(t, []bool{true, false}, []bool{render(true), render(false)})
}

// controlpanel.js sets the access options in place, so typed text stays. The
// links still work without the script.
func TestManagementTokensPage_should_mark_the_quick_fill_links_for_the_script(t *testing.T) {
	html := renderToString(t, ManagementTokensPage(ManagementTokensView{TenantID: 1, ProjectID: 2}))

	assert.Equal(t, []int{1, 1}, []int{
		strings.Count(html, `?fill=read_only" role="button" data-fill="read"`),
		strings.Count(html, `?fill=read_write" role="button" data-fill="write"`),
	})
}

func TestFleetDetailPage_should_show_the_status_badge_in_the_header(t *testing.T) {
	html := renderToString(t, FleetDetailPage(FleetDetailView{Allocation: AllocationView{ID: 1, Status: "ready"}}))

	assert.Equal(t, 2, strings.Count(html, `<span class="badge badge-active">ready</span>`))
}

func TestActionsThatTakeAccessAway_should_be_red(t *testing.T) {
	team := TeamView{
		TenantID: 1, FleetEnabled: true,
		Members: []TeamMemberView{{MembershipID: 1, UserID: 2, Email: "a@example.com", FleetOperator: true}},
		Pending: []PendingInviteView{{ID: 3, Email: "b@example.com"}},
	}
	html := renderToString(t, TeamPage(team)) + renderToString(t, PlayerDetailPage(PlayerDetailView{TenantID: 1, ProjectID: 2}))

	for label, count := range map[string]int{"Remove": 1, "Revoke": 2, "Disable player (this Game Project)": 1} {
		assert.Equal(t, count, strings.Count(html, `class="contrast outline btn-inline">`+label+`</button>`), label)
	}
}

func TestRateLimitsPage_should_put_quotas_first_and_read_only_limits_last(t *testing.T) {
	html := renderToString(t, RateLimitsPage(RateLimitsView{TenantID: 1, ConnectionDefaultSustained: 2500, ConnectionDefaultCeiling: 5000}))

	last := -1
	for _, title := range []string{"Account Tenant quotas", "Invite quotas", "Storage limits", "Realtime connection limit", "HTTP API limit"} {
		at := strings.Index(html, "<h2>"+title+"</h2>")
		assert.Greater(t, at, last, title)
		last = at
	}
	assert.Contains(t, html, "<strong>2,500</strong> sustained, <strong>5,000</strong> temporary (tier default).")
}
