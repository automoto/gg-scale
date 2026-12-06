package controlpanel

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSetTenantTier_rejects_out_of_range_class_before_database_access(t *testing.T) {
	h := &Handler{}

	for _, target := range []int16{-1, 4} {
		changed, err := h.setTenantTier(context.Background(), 1, 2, target)

		assert.False(t, changed, "target=%d", target)
		assert.ErrorIs(t, err, errInvalidTenantTier, "target=%d", target)
	}
}

func TestSetTenantFeatureGrant_rejects_unknown_feature_before_database_access(t *testing.T) {
	h := &Handler{}

	changed, err := h.setTenantFeatureGrant(context.Background(), 1, 2, "not_a_feature", true)

	assert.False(t, changed)
	assert.ErrorIs(t, err, errInvalidFeature)
}

func TestTenantSettingsPage_renders_tier_form_for_platform_admin(t *testing.T) {
	html := renderToString(t, TenantSettingsPage(TenantSettingsView{
		TenantID: 3, TenantName: "acme", Tier: "tier_0",
		IsPlatformAdmin: true,
	}))
	// Players are linked by project admins, never self-join: no public-joining control.
	assert.NotContains(t, html, "public-joining")
	assert.NotContains(t, html, "Public joining")
	// The HTTP API limit card now lives only on the rate-limits page.
	assert.NotContains(t, html, "Save API limit")
	assert.NotContains(t, html, "/v1/control-panel/tenants/3/rate-limits/api")
	// Platform admins can directly move a tenant to any class, including down.
	assert.Contains(t, html, `/v1/control-panel/tenants/3/settings/tier`)
	assert.Contains(t, html, `name="tier"`)
	assert.Contains(t, html, `<option value="0" selected>tier_0</option>`)
	assert.Contains(t, html, `<option value="3">tier_3</option>`)
	// The page links out to the rate-limits page where API/invite limits live.
	assert.Contains(t, html, `/v1/control-panel/tenants/3/rate-limits"`)
}

func TestTenantSettingsPage_hides_tier_form_for_non_platform_admin(t *testing.T) {
	html := renderToString(t, TenantSettingsPage(TenantSettingsView{
		TenantID: 3, IsPlatformAdmin: false,
	}))
	assert.NotContains(t, html, `name="tier"`)
	assert.NotContains(t, html, "/settings/tier")
	// The API limit card is not on this page for anyone now.
	assert.NotContains(t, html, "Save API limit")
}

func TestTenantSettingsPage_renders_feature_grant_controls_for_platform_admin(t *testing.T) {
	html := renderToString(t, TenantSettingsPage(TenantSettingsView{
		TenantID: 3, TenantName: "acme", Tier: "tier_0", IsPlatformAdmin: true,
		AdminFeatureGrants: []AdminFeatureGrantView{
			{Value: "p2p_relay", Label: "P2P relay (TURN)", Enabled: false, EnvAllowed: true},
			{Value: "dedicated_servers", Label: "Dedicated game-server fleets", Enabled: true, EnvAllowed: true},
		},
	}))
	// The form posts to the admin feature-grant route with the feature name.
	assert.Contains(t, html, `/v1/control-panel/tenants/3/settings/features`)
	assert.Contains(t, html, `name="feature" value="p2p_relay"`)
	assert.Contains(t, html, `name="feature" value="dedicated_servers"`)
	// An off feature with the env switch on offers an Enable (enabled=on) action.
	assert.Contains(t, html, `value="on"`)
	assert.Contains(t, html, "Enable")
	// An on feature offers a Disable (enabled=off) action.
	assert.Contains(t, html, `value="off"`)
	assert.Contains(t, html, "Disable")
}

func TestTenantSettingsPage_shows_env_off_note_and_no_enable_action(t *testing.T) {
	html := renderToString(t, TenantSettingsPage(TenantSettingsView{
		TenantID: 3, IsPlatformAdmin: true,
		AdminFeatureGrants: []AdminFeatureGrantView{
			{Value: "p2p_relay", Label: "P2P relay (TURN)", Enabled: false, EnvAllowed: false},
		},
	}))
	// A disabled feature the server can't serve is shown but not enable-able.
	assert.NotContains(t, html, `value="on"`)
	assert.NotContains(t, html, ">Enable</button>")
}

func TestTenantSettingsPage_hides_feature_grant_controls_for_non_platform_admin(t *testing.T) {
	html := renderToString(t, TenantSettingsPage(TenantSettingsView{
		TenantID: 3, IsPlatformAdmin: false,
		AdminFeatureGrants: []AdminFeatureGrantView{
			{Value: "p2p_relay", Label: "P2P relay (TURN)", Enabled: false, EnvAllowed: true},
		},
	}))
	assert.NotContains(t, html, "/settings/features")
	assert.NotContains(t, html, `name="feature"`)
}

func TestProjectSettingsPage_shows_invite_quota_forms(t *testing.T) {
	html := renderToString(t, ProjectSettingsPage(ProjectSettingsView{
		TenantID: 3, ProjectID: 8, ProjectName: "arcade",
		DefaultInviterHour: 5, DefaultDomainDay: 50,
	}))
	// Players are linked by project admins, never self-join: no public-joining control.
	assert.NotContains(t, html, "public-joining")
	assert.NotContains(t, html, "Public joining")
	assert.Contains(t, html, "/v1/control-panel/tenants/3/rate-limits/projects/8/invites")
	assert.Contains(t, html, `name="return" value="project_settings"`)
}

func TestProjectSettingsPage_shows_remote_config_form(t *testing.T) {
	html := renderToString(t, ProjectSettingsPage(ProjectSettingsView{
		Tab: settingsTabRemoteConfig, TenantID: 3, ProjectID: 8, ProjectName: "arcade",
		RemoteConfig: `{
  "maintenance_mode": false
}`,
	}))
	assert.Contains(t, html, "/v1/control-panel/tenants/3/projects/8/config")
	assert.Contains(t, html, `name="config"`)
	assert.Contains(t, html, `&#34;maintenance_mode&#34;: false`)
}

func TestNormalizeRemoteConfig_acceptsJSONObjects(t *testing.T) {
	got, err := normalizeRemoteConfig(`{"minimum_client_version":"1.4.0","maintenance_mode":false}`)

	assert.NoError(t, err)
	assert.JSONEq(t, `{"maintenance_mode":false,"minimum_client_version":"1.4.0"}`, string(got))
}

func TestNormalizeRemoteConfig_rejectsNonObjectsAndInvalidJSON(t *testing.T) {
	for _, input := range []string{"", "null", "[]", `{"unfinished":`} {
		_, err := normalizeRemoteConfig(input)

		assert.Error(t, err, "input=%q", input)
	}
}

func TestServerSettingsPage_is_read_only(t *testing.T) {
	html := renderToString(t, ServerSettingsPage(ServerSettingsView{
		Snapshot: ServerSettingsSnapshot{Env: "production", HTTPAddr: ":8080"},
	}))
	assert.Contains(t, html, "production")
	// Read-only: no settings forms or editable controls (the only forms are the
	// layout's logout forms in the sidebar and the phone drawer).
	assert.Equal(t, 2, strings.Count(html, "<form"), "server settings page adds no forms")
	assert.NotContains(t, html, `name="return"`)
	assert.NotContains(t, html, "Save")
}
