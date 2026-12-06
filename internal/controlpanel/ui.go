package controlpanel

import (
	"maps"
	"net/url"
	"strconv"
)

// requestFlowDiagram is the diagram on the help page. It is a Go string because
// templ joins the lines of literal text, also inside a <pre>.
const requestFlowDiagram = `your game ──► GG Scale HTTP API
              │
              ├─ Authorization: Bearer <api_key>     → resolves to an Account Tenant (and maybe a Game Project)
              └─ X-Session-Token: <player session>   → resolves to a Player inside that Account Tenant
              │
              ▼
       Postgres (Row-Level Security)
       Only rows belonging to that tenant_id are visible.`

// emptyListText says why a list shows no rows: the page is past the end, the
// search has no match, or there is no data yet. The page comes first, because
// an earlier page can have matches.
func emptyListText(noun, search string, page int) string {
	if page > 1 {
		return "No " + noun + " on this page."
	}
	if search != "" {
		return "No " + noun + " match “" + search + "”."
	}
	return "No " + noun + " yet."
}

// rowRange labels the rows of one page, for example "26 to 50 of at least 51".
func rowRange(page, perPage, rows int, total int64, hasNext bool) string {
	first := max(page-1, 0)*perPage + 1
	return strconv.Itoa(first) + " to " + strconv.Itoa(first+rows-1) + " of " + approximateTotalLabel(total, hasNext)
}

// pagerView is the Previous and Next links under a paged list. Filter holds the
// query values to keep, such as the search.
type pagerView struct {
	Base    string
	Filter  url.Values
	Page    int
	HasNext bool
}

func (p pagerView) link(page int) string {
	q := url.Values{}
	maps.Copy(q, p.Filter)
	q.Set("page", strconv.Itoa(page))
	return p.Base + "?" + q.Encode()
}

func (p pagerView) previous() string {
	if p.Page <= 1 {
		return ""
	}
	return p.link(p.Page - 1)
}

// next stops at maxControlPanelPage: pageParam gives that page for any higher
// number, so a link past it would open the same page again.
func (p pagerView) next() string {
	if !p.HasNext || p.Page >= maxControlPanelPage {
		return ""
	}
	return p.link(p.Page + 1)
}

// searchFilter keeps the search across pages. An empty search adds nothing.
func searchFilter(search string) url.Values {
	if search == "" {
		return nil
	}
	return url.Values{"q": {search}}
}

func allocationsFilter(includeTerminal bool) url.Values {
	if !includeTerminal {
		return nil
	}
	return url.Values{"all": {"1"}}
}

// statusBadgeClass colors a status: green for good, red for failed or refused,
// grey for the rest. Blue is for roles only.
func statusBadgeClass(status string) string {
	switch status {
	case "active", "ready", "allocated", "matched", "approved":
		return "badge badge-active"
	case "failed", "denied":
		return "badge badge-warning"
	}
	return "badge"
}

// settingsTab is one page of the Account Tenant or Game Project settings. The
// value is the last part of its path; the general tab has none.
type settingsTab string

const (
	settingsTabGeneral      settingsTab = ""
	settingsTabRemoteConfig settingsTab = "remote-config"
	settingsTabOrigins      settingsTab = "browser-origins"
	settingsTabSteam        settingsTab = "steam"
	settingsTabTokens       settingsTab = "management-tokens"
	settingsTabCustomToken  settingsTab = "custom-token"
	settingsTabPlan         settingsTab = "plan"
)

type settingsTabLink struct {
	Tab   settingsTab
	Label string
	Path  string
}

func tenantSettingsTabPath(tenantID int64, tab settingsTab) string {
	return settingsTabPath(pathTenantsPrefix+strconv.FormatInt(tenantID, 10)+"/settings", tab)
}

func projectSettingsTabPath(tenantID, projectID int64, tab settingsTab) string {
	return settingsTabPath(projectSettingsPathTpl(tenantID, projectID), tab)
}

func settingsTabPath(base string, tab settingsTab) string {
	if tab == settingsTabGeneral {
		return base
	}
	return base + "/" + string(tab)
}

func tenantSettingsTabs(tenantID int64) []settingsTabLink {
	return []settingsTabLink{
		{settingsTabGeneral, "General", tenantSettingsTabPath(tenantID, settingsTabGeneral)},
		{settingsTabCustomToken, "Custom token sign-in", tenantSettingsTabPath(tenantID, settingsTabCustomToken)},
		{settingsTabPlan, "Plan and requests", tenantSettingsTabPath(tenantID, settingsTabPlan)},
	}
}

// projectSettingsTabs links the management tokens page only when that feature
// is on: without it the page does not exist.
func projectSettingsTabs(tenantID, projectID int64, managementAPI bool) []settingsTabLink {
	tabs := []settingsTabLink{
		{settingsTabGeneral, "General", projectSettingsTabPath(tenantID, projectID, settingsTabGeneral)},
		{settingsTabRemoteConfig, "Remote config", projectSettingsTabPath(tenantID, projectID, settingsTabRemoteConfig)},
		{settingsTabOrigins, "Browser origins", projectSettingsTabPath(tenantID, projectID, settingsTabOrigins)},
		{settingsTabSteam, "Steam sign-in", projectSettingsTabPath(tenantID, projectID, settingsTabSteam)},
	}
	if managementAPI {
		tabs = append(tabs, settingsTabLink{settingsTabTokens, "Management tokens", managementTokensPath(tenantID, projectID)})
	}
	return tabs
}
