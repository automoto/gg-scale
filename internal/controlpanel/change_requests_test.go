package controlpanel

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/gamesession"
)

func TestParseRequestedTier(t *testing.T) {
	cases := []struct {
		in      string
		want    int16
		wantErr bool
	}{
		{"1", 1, false},
		{"3", 3, false},
		{"0", 0, false},
		{"4", 0, true},
		{"-1", 0, true},
		{"", 0, true},
		{"two", 0, true},
	}
	for _, tc := range cases {
		got, err := parseRequestedTier(tc.in)
		if tc.wantErr {
			assert.Error(t, err, "in=%q", tc.in)
			continue
		}
		assert.NoError(t, err, "in=%q", tc.in)
		assert.Equal(t, tc.want, got, "in=%q", tc.in)
	}
}

func TestParseRequestedLimit(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"0", 0, false},
		{"500", 500, false},
		{" 2500 ", 2500, false},
		{"-1", -1, false},
		{"-2", 0, true},
		{"", 0, true},
		{"lots", 0, true},
	}
	for _, tc := range cases {
		got, err := parseRequestedLimit(tc.in)
		if tc.wantErr {
			assert.Error(t, err, "in=%q", tc.in)
			continue
		}
		assert.NoError(t, err, "in=%q", tc.in)
		assert.Equal(t, tc.want, got, "in=%q", tc.in)
	}
}

func TestValidateOverrideLimit_open_sessions_bounded_by_hard_cap(t *testing.T) {
	assert.NoError(t, validateOverrideLimit("open_sessions", 0))
	assert.NoError(t, validateOverrideLimit("open_sessions", gamesession.SessionsHardCap))
	assert.Error(t, validateOverrideLimit("open_sessions", gamesession.SessionsHardCap+1),
		"an override above the hard cap promises capacity creation will never grant")
	assert.Error(t, validateOverrideLimit("open_sessions", -1),
		"unlimited is impossible under the absolute hard cap")
}

func TestValidateOverrideLimit_other_axes_allow_unlimited(t *testing.T) {
	assert.NoError(t, validateOverrideLimit("players", -1))
	assert.NoError(t, validateOverrideLimit("relay_sessions", 0))
	assert.NoError(t, validateOverrideLimit("storage", 1099511627776))
}

func TestIsQuotaAxis(t *testing.T) {
	assert.True(t, isQuotaAxis("open_sessions"))
	assert.True(t, isQuotaAxis("players"))
	assert.False(t, isQuotaAxis("p2p_relay"), "features are not quota axes")
	assert.False(t, isQuotaAxis(""))
}

func TestQuotaOverrideDetail(t *testing.T) {
	axis := "open_sessions"
	limit := int64(9000)
	unlimited := int64(-1)

	assert.Equal(t, "Open game sessions per Game Project → 9000", quotaOverrideDetail(&axis, &limit))
	assert.Equal(t, "Open game sessions per Game Project → unlimited", quotaOverrideDetail(&axis, &unlimited))
	assert.Equal(t, "", quotaOverrideDetail(nil, &limit), "missing axis renders empty")
	assert.Equal(t, "", quotaOverrideDetail(&axis, nil), "missing limit renders empty")
}

func TestTierIsUpgrade(t *testing.T) {
	cases := []struct {
		name      string
		requested int16
		current   int16
		want      bool
	}{
		{"above current is an upgrade", 2, 1, true},
		{"top from bottom is an upgrade", 3, 0, true},
		{"same class is not an upgrade", 2, 2, false},
		{"below current is not an upgrade", 0, 2, false},
		{"out-of-range current clamps to tier_0", 1, 99, true},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, tierIsUpgrade(tc.requested, tc.current), tc.name)
	}
}

func TestFeatureEnabledByEnv_respects_kill_switches(t *testing.T) {
	on := &Handler{cfg: Config{FleetEnabled: true, RelayEnabled: true}}
	off := &Handler{cfg: Config{FleetEnabled: false, RelayEnabled: false}}

	assert.True(t, on.featureEnabledByEnv("p2p_relay"))
	assert.True(t, on.featureEnabledByEnv("dedicated_servers"))
	assert.False(t, off.featureEnabledByEnv("p2p_relay"))
	assert.False(t, off.featureEnabledByEnv("dedicated_servers"))
	assert.False(t, on.featureEnabledByEnv("matchmaker"), "matchmaker is not a requestable feature")
}

func TestIsRequestableFeature_only_env_enabled_known_features(t *testing.T) {
	on := &Handler{cfg: Config{FleetEnabled: true, RelayEnabled: true}}
	assert.True(t, on.isRequestableFeature("dedicated_servers"))
	assert.False(t, on.isRequestableFeature("unknown_feature"))

	relayOff := &Handler{cfg: Config{FleetEnabled: true, RelayEnabled: false}}
	assert.False(t, relayOff.isRequestableFeature("p2p_relay"))
}

func TestFeatureSwitch_fleet_connections_should_need_the_fleet_switch_and_a_project_plugin(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantOn  bool
		wantKey bool
	}{
		{"switch and plugin", Config{FleetEnabled: true, FleetProjectPlugins: []string{"agones"}}, true, true},
		{"switch with no plugin", Config{FleetEnabled: true}, false, true},
		{"plugin with no switch", Config{FleetProjectPlugins: []string{"agones"}}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{cfg: tc.cfg}

			on, known := h.featureSwitch("fleet_connections")

			assert.Equal(t, []bool{tc.wantOn, tc.wantKey}, []bool{on, known})
		})
	}
}

func TestIsRequestableFeature_should_offer_fleet_connections_with_its_switch(t *testing.T) {
	h := &Handler{cfg: Config{FleetEnabled: true, FleetProjectPlugins: []string{"agones"}}}

	assert.True(t, h.isRequestableFeature("fleet_connections"))
}

func TestIsGrantableFeature_should_accept_fleet_connections(t *testing.T) {
	assert.True(t, isGrantableFeature("fleet_connections"))
}

func TestChangeRequestsPage_lists_pending_requests(t *testing.T) {
	html := renderToString(t, ChangeRequestsPage(ChangeRequestsView{
		Requests: []PendingChangeRequestView{
			{ID: 1, TenantID: 7, TenantName: "acme", CurrentTier: "tier_0", Kind: "tier_upgrade", Target: "tier_2", Note: "launch soon", CreatedAt: time.Unix(0, 0)},
			{ID: 2, TenantID: 8, TenantName: "globex", CurrentTier: "tier_1", Kind: "feature", Target: "p2p_relay", CreatedAt: time.Unix(0, 0)},
		},
	}))
	assert.Contains(t, html, "acme")
	assert.Contains(t, html, "tier_0")
	assert.Contains(t, html, "tier_2")
	assert.Contains(t, html, "p2p_relay")
	assert.Contains(t, html, "/change-requests/1/approve")
	assert.Contains(t, html, "/change-requests/2/deny")
}

func TestChangeRequestsPage_empty_state(t *testing.T) {
	html := renderToString(t, ChangeRequestsPage(ChangeRequestsView{}))
	assert.Contains(t, html, "No pending requests")
}

func TestTenantSettingsPage_renders_denied_reason(t *testing.T) {
	html := renderToString(t, TenantSettingsPage(TenantSettingsView{
		Tab: settingsTabPlan, TenantID: 3, TenantName: "acme", Tier: "tier_0",
		CanRequestUpgrade: true,
		UpgradeTargets:    []FeatureOptionView{{Value: "1", Label: "tier_1"}},
		ChangeRequests: []ChangeRequestView{
			{Kind: "feature", Detail: "p2p_relay", Status: "denied", ReviewReason: "not on this plan"},
		},
	}))
	assert.Contains(t, html, "Request tier upgrade")
	assert.Contains(t, html, "not on this plan")
	assert.True(t, strings.Contains(html, "settings/change-requests"), "form posts to the submit route")
}

func TestChangeRequestDecisionEmail_uses_account_tenant_name(t *testing.T) {
	subject, body := changeRequestDecisionEmail(sqlcgen.GetTenantChangeRequestByIDRow{}, true)

	assert.Equal(t, "Your GG Scale change request was approved", subject)
	assert.Contains(t, body, "applied to your Account Tenant")
}

func TestChangeRequestDecisionEmail_should_use_the_saved_deny_reason(t *testing.T) {
	reason := "not on this plan"

	_, body := changeRequestDecisionEmail(sqlcgen.GetTenantChangeRequestByIDRow{ReviewReason: &reason}, false)

	assert.Contains(t, body, "Reason: not on this plan")
}

func TestAgonesGrantWarning(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		target    string
		backend   string
		isolation bool
		want      bool
	}{
		{"should_warn_for_the_plugin_grant_when_agones_runs_without_isolation", changeKindFeature, "fleet_plugin_backend", "plugin:agones", false, true},
		{"should_not_warn_when_isolation_is_on", changeKindFeature, "fleet_plugin_backend", "plugin:agones", true, false},
		{"should_not_warn_for_the_plugin_grant_of_another_plugin", changeKindFeature, "fleet_plugin_backend", "plugin:ovh", false, false},
		{"should_not_warn_for_the_old_agones_grant", changeKindFeature, "fleet_agones_backend", "plugin:agones", false, false},
		{"should_not_warn_for_another_feature", changeKindFeature, "dedicated_servers", "plugin:agones", false, false},
		{"should_not_warn_for_a_tier_upgrade", changeKindTierUpgrade, "tier_1", "plugin:agones", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := agonesGrantWarning(PendingChangeRequestView{Kind: tc.kind, Target: tc.target}, tc.backend, tc.isolation)

			assert.Equal(t, tc.want, got != "")
		})
	}
}

func TestChangeRequestsPage_should_show_the_warning_of_a_request(t *testing.T) {
	html := renderToString(t, ChangeRequestsPage(ChangeRequestsView{
		Requests: []PendingChangeRequestView{{ID: 1, Kind: changeKindFeature, Target: "fleet_plugin_backend", Warning: agonesIsolationOffWarning}},
	}))

	assert.Contains(t, html, "Agones project isolation is off.")
}

func TestAgonesIsolationOffWarning_should_name_the_plugin_grant(t *testing.T) {
	assert.Contains(t, agonesIsolationOffWarning, "fleet_plugin_backend grant")
}
