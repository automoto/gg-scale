package controlpanel

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func renderToString(t *testing.T, c templ.Component) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, c.Render(context.Background(), &buf))
	return buf.String()
}

func TestTimeString_marks_values_as_utc(t *testing.T) {
	at := time.Date(2026, 7, 6, 14, 30, 0, 0, time.FixedZone("CEST", 2*3600))
	assert.Equal(t, "12:30 2026/07/06 UTC", timeString(at))
	assert.Equal(t, "-", timeString(time.Time{}))
}

func TestPlayersPage_LabelsNonFinalPageAsApproximate(t *testing.T) {
	html := renderToString(t, PlayersPage(PlayersView{
		UserEmail: "alice@example.com",
		TenantID:  1,
		ProjectID: 2,
		Players:   []PlayerView{{ID: 3, Email: "player@example.com"}},
		Total:     26,
		HasNext:   true,
	}))

	assert.Contains(t, html, "Showing 1 to 1 of at least 26.")
}

func TestAccountPage_TwoFactorCardStates(t *testing.T) {
	tests := []struct {
		name        string
		vm          AccountView
		contains    string
		notContains string
	}{
		{
			name:        "should_offer_enable_when_available_and_not_enrolled",
			vm:          AccountView{TwoFactorAvailable: true, HasPassword: true},
			contains:    "/v1/control-panel/account/2fa/setup",
			notContains: "/v1/control-panel/account/2fa/disable",
		},
		{
			name:        "should_ask_for_the_current_password_before_setup",
			vm:          AccountView{TwoFactorAvailable: true, HasPassword: true},
			contains:    `<input id="setup_password" name="current_password" type="password" autocomplete="current-password" required aria-describedby="setup_password-error">`,
			notContains: `id="setup_password-error"`,
		},
		{
			name: "should_show_the_setup_password_error",
			vm: AccountView{TwoFactorAvailable: true, HasPassword: true,
				FieldErrors: map[string]string{"setup_password": "Current password is incorrect"}},
			contains:    `<small class="field-error" id="setup_password-error">Current password is incorrect</small>`,
			notContains: "/v1/control-panel/account/2fa/disable",
		},
		{
			name:        "should_tell_a_user_with_no_password_to_set_one",
			vm:          AccountView{TwoFactorAvailable: true},
			contains:    "Set a password first: use the forgot-password page, then come back.",
			notContains: "/v1/control-panel/account/2fa/setup",
		},
		{
			name:        "should_offer_disable_and_regenerate_when_enrolled",
			vm:          AccountView{TwoFactorAvailable: true, TwoFactorEnabled: true, BackupCodesRemaining: 7},
			contains:    "/v1/control-panel/account/2fa/disable",
			notContains: "/v1/control-panel/account/2fa/setup",
		},
		{
			name:        "should_explain_when_server_has_no_key",
			vm:          AccountView{},
			contains:    "Not available on this server",
			notContains: "/v1/control-panel/account/2fa/setup",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			html := renderToString(t, AccountPage(tt.vm))

			assert.Contains(t, html, tt.contains)
			assert.NotContains(t, html, tt.notContains)
		})
	}
}

func TestAccountPage_ShowsBackupCodesRemaining(t *testing.T) {
	html := renderToString(t, AccountPage(AccountView{TwoFactorAvailable: true, TwoFactorEnabled: true, BackupCodesRemaining: 7}))

	assert.Contains(t, html, "Backup codes remaining: 7.")
}

func TestTwoFactorSetupPage_RendersQRAndSecret(t *testing.T) {
	html := renderToString(t, TwoFactorSetupPage(TwoFactorSetupView{
		QRDataURI: "data:image/png;base64,AAAA",
		Secret:    "ABCD EFGH",
	}))

	assert.Contains(t, html, `src="data:image/png;base64,AAAA"`)
	assert.Contains(t, html, "ABCD EFGH")
	assert.Contains(t, html, "/v1/control-panel/account/2fa/confirm")
}

func TestTwoFactorSetupPage_should_ask_for_the_current_password_to_confirm(t *testing.T) {
	html := renderToString(t, TwoFactorSetupPage(TwoFactorSetupView{}))

	_, form, _ := strings.Cut(html, `action="/v1/control-panel/account/2fa/confirm"`)
	form, _, _ = strings.Cut(form, "</form>")

	assert.Contains(t, form, `<input id="confirm_password" name="current_password" type="password" autocomplete="current-password" required>`)
}

func TestVerifyPage_should_say_that_the_email_code_has_8_digits(t *testing.T) {
	html := renderToString(t, VerifyPage(VerifyView{Email: "alice@example.com"}))

	assert.Contains(t, html, "We sent an 8-digit code to")
}

func TestVerifyPage_should_take_8_digits_in_the_code_input(t *testing.T) {
	html := renderToString(t, VerifyPage(VerifyView{Email: "alice@example.com"}))

	assert.Contains(t, html, `name="code" type="text" inputmode="numeric" pattern="[0-9]{8}" maxlength="8"`)
}

// A code of an authenticator app has 6 digits. Only the email code has 8.
func TestTwoFactorPages_should_keep_the_6_digit_text_of_the_authenticator_code(t *testing.T) {
	pages := map[string]string{
		"challenge": renderToString(t, TwoFactorChallengePage(TwoFactorChallengeView{})),
		"setup":     renderToString(t, TwoFactorSetupPage(TwoFactorSetupView{QRDataURI: "data:image/png;base64,AAAA", Secret: "ABCD EFGH"})),
	}
	for name, html := range pages {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, html, "6-digit code")
		})
	}
}

func TestTwoFactorChallengePage_HasTrustDeviceAndNoCSRF(t *testing.T) {
	html := renderToString(t, TwoFactorChallengePage(TwoFactorChallengeView{Error: "That code is incorrect."}))

	assert.Contains(t, html, `name="trust_device"`)
	assert.Contains(t, html, `name="code"`)
	assert.Contains(t, html, "That code is incorrect.")
	// Mirrors the login POST: pre-session, no CSRF field.
	assert.NotContains(t, html, `name="_csrf"`)
}

func TestTwoFactorBackupCodesPage_ListsCodes(t *testing.T) {
	html := renderToString(t, TwoFactorBackupCodesPage(TwoFactorBackupCodesView{
		Codes: []string{"abc23-def45", "ghj67-klm23"},
	}))

	assert.Contains(t, html, "abc23-def45")
	assert.Contains(t, html, "ghj67-klm23")
	assert.Contains(t, html, "shown again")
}

func TestLoginPage_RendersFieldErrors(t *testing.T) {
	html := renderToString(t, LoginPage(LoginView{
		Email:       "bob@example.com",
		FieldErrors: map[string]string{"email": "Enter a valid email address"},
	}))
	assert.Contains(t, html, `class="field-error"`)
	assert.Contains(t, html, `id="email-error"`)
	assert.Contains(t, html, "Enter a valid email address")
	assert.NotContains(t, html, `id="password-error"`, "no error means no field-error element")
}

func TestControlPanelHeadUsesExternalScriptsAndSafeHTMXConfig(t *testing.T) {
	html := renderToString(t, LoginPage(LoginView{}))

	assert.Contains(t, html, `name="htmx-config"`)
	assert.Contains(t, html, "includeIndicatorStyles")
	assert.Contains(t, html, "allowEval")
	assert.Contains(t, html, "allowScriptTags")
	assert.Contains(t, html, `src="/v1/control-panel/assets/htmx.min.js?v=`)
	assert.Contains(t, html, `src="/v1/control-panel/assets/controlpanel.js?v=`)
	assert.Contains(t, html, `rel="icon" type="image/svg+xml" href="/v1/assets/favicon.svg?v=`)
	assert.NotContains(t, html, `unsafe-inline`)
}

func TestControlPanelConfirmFormsUseDataAttributes(t *testing.T) {
	tests := []struct {
		name string
		page templ.Component
	}{
		{
			name: "team",
			page: TeamPage(TeamView{
				TenantID:  1,
				CSRFToken: "tok",
				Members: []TeamMemberView{
					{MembershipID: 10, UserID: 20, Email: "member@example.com"},
				},
				Pending: []PendingInviteView{
					{ID: 30, Email: "pending@example.com"},
				},
			}),
		},
		{
			name: "platform users",
			page: PlatformUsersPage(PlatformUsersView{
				CSRFToken: "tok",
				Users: []UserView{
					{ID: 40, Email: "user@example.com"},
				},
			}),
		},
		{
			name: "edit fleet",
			page: EditFleetPage(EditFleetView{
				TenantID: 1, ProjectID: 2, FleetID: 5, Name: "primary",
				Backend: "plugin:agones", BackendConfigured: "plugin:agones",
				Config: map[string]string{"fleet_name": "doomerang"},
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			html := renderToString(t, tt.page)
			assert.NotContains(t, html, `onsubmit=`)
			assert.Contains(t, html, `data-confirm=`)
		})
	}
}

func TestHomePage_RendersPlatformMenuWhenAuthorized(t *testing.T) {
	html := renderToString(t, HomePage(HomeView{
		UserEmail:       "admin@example.com",
		CSRFToken:       "tok",
		IsPlatformAdmin: true,
	}))

	assert.Contains(t, html, "<summary>Menu</summary>")
	assert.Contains(t, html, `<p class="nav-group">Admin</p>`)
	assert.Contains(t, html, `href="/v1/control-panel/admin/users"`)
	assert.Contains(t, html, `href="/v1/control-panel/admin/player-accounts"`)
	assert.Contains(t, html, `href="/v1/control-panel" aria-current="page">`+contextEntry("Account Tenant", "All Account Tenants"))
}

func TestHomePage_HidesAdminItemsWhenNotAuthorized(t *testing.T) {
	html := renderToString(t, HomePage(HomeView{UserEmail: "user@example.com"}))

	// The Menu itself is always present now; only the Admin section is gated.
	assert.Contains(t, html, "<summary>Menu</summary>")
	assert.NotContains(t, html, `<p class="nav-group">Admin</p>`)
	assert.NotContains(t, html, `href="/v1/control-panel/admin/users"`)
}

func TestHomePage_AutoScopesSingleTenantMember(t *testing.T) {
	html := renderToString(t, HomePage(HomeView{
		UserEmail: "solo@example.com",
		Tenants:   []TenantView{{ID: 5, Name: "Acme"}},
	}))

	// A non-platform admin with exactly one tenant is auto-scoped: the Menu
	// surfaces that tenant's pages on the landing page. /rate-limits is nav-only
	// (the tenant-list row menu never links to it), so it proves the nav section.
	assert.Contains(t, html, `href="/v1/control-panel/tenants/5/rate-limits"`)
}

func TestHomePage_DoesNotAutoScopeMultipleTenants(t *testing.T) {
	html := renderToString(t, HomePage(HomeView{
		UserEmail: "multi@example.com",
		Tenants:   []TenantView{{ID: 5, Name: "Acme"}, {ID: 6, Name: "Beta"}},
	}))

	// Ambiguous membership: no tenant is pre-selected, so the Menu carries no
	// tenant section until the user picks one (/rate-limits is nav-only).
	assert.NotContains(t, html, `href="/v1/control-panel/tenants/5/rate-limits"`)
}

func TestProjectsPage_RendersTenantNavigationAndNoSecondaryHeaderButtons(t *testing.T) {
	html := renderToString(t, ProjectsPage(ProjectsView{
		UserEmail: "alice@example.com",
		TenantID:  42,
		CSRFToken: "tok",
	}))

	assert.Contains(t, html, "<summary>Menu</summary>")
	assert.Contains(t, html, `href="/v1/control-panel/tenants/42/api-keys"`)
	assert.Contains(t, html, `aria-current="page">Game Projects</a>`)
	assert.NotContains(t, html, `role="button" class="secondary outline btn-inline">Settings</a>`)
	assert.NotContains(t, html, `role="button" class="secondary outline btn-inline">Rate limits</a>`)
}

func TestPlayersPage_RendersProjectNavigationAndCompactTableAction(t *testing.T) {
	html := renderToString(t, PlayersPage(PlayersView{
		UserEmail: "alice@example.com",
		TenantID:  42,
		ProjectID: 7,
		CSRFToken: "tok",
		Players:   []PlayerView{{ID: 9, Email: "p@example.com"}},
	}))

	assert.Contains(t, html, `href="/v1/control-panel/tenants/42/projects/7/leaderboards"`)
	assert.Contains(t, html, `aria-current="page">Players</a>`)
	assert.Contains(t, html, `class="filter-form"`)
	assert.Contains(t, html, `role="button" class="secondary outline btn-inline">View</a>`)
}

func TestProjectsPage_HasNewProjectButtonInHeader(t *testing.T) {
	html := renderToString(t, ProjectsPage(ProjectsView{
		UserEmail: "alice@example.com",
		TenantID:  42,
		CSRFToken: "tok",
	}))
	assert.Contains(t, html, `href="/v1/control-panel/tenants/42/projects/new"`)
	assert.Contains(t, html, "+ New Game Project")
	assert.NotContains(t, html, `<h2>Create Game Project</h2>`, "the inline create form moved to its own page")
}

func TestAPIKeysPage_feature_dialog_reflects_grantability(t *testing.T) {
	vm := APIKeysView{
		UserEmail: "alice@example.com",
		TenantID:  42,
		CSRFToken: "tok",
		Keys: []APIKeyView{
			{ID: 1, Label: "granted-fleet", Scopes: []string{"fleet"}, FleetGrantable: true},
			{ID: 2, Label: "grantable-relay", RelayGrantable: true},
			{ID: 3, Label: "no-access"},
		},
	}
	html := renderToString(t, APIKeysPage(vm))

	assert.NotContains(t, html, "Grant Matchmaker")
	assert.NotContains(t, html, "Grant Fleet")
	assert.NotContains(t, html, "Grant Relay")
	assert.Contains(t, html, `hx-get="/v1/control-panel/tenants/42/api-keys/1/features"`)
	assert.Contains(t, html, `hx-target="#modal-root"`)
	assert.NotContains(t, html, "<dialog")
	assert.Contains(t, html, "Manage features")
}

func TestAPIKeyFeaturesDialog_reflects_grantability(t *testing.T) {
	html := renderToString(t, APIKeyFeaturesDialog(42, "tok", APIKeyView{
		ID: 2, Label: "grantable-relay", Scopes: []string{"fleet"}, RelayGrantable: true,
	}))

	assert.Contains(t, html, `<dialog class="feature-dialog">`)
	assert.Contains(t, html, `/api-keys/2/features"`)
	assert.Contains(t, html, "Dedicated servers")
	assert.Contains(t, html, `value="fleet" checked`)
	assert.Contains(t, html, `value="p2p_relay"`)
	assert.Contains(t, html, "Available")
	assert.Contains(t, html, "Not available for this Game Project")
}

func TestAPIKeysPage_revocation_has_specific_confirmation(t *testing.T) {
	html := renderToString(t, APIKeysPage(APIKeysView{
		UserEmail: "alice@example.com",
		TenantID:  42,
		CSRFToken: "tok",
		Keys:      []APIKeyView{{ID: 1, Label: "key"}},
	}))

	assert.Contains(t, html, `data-confirm="Revoke this API key? Clients using it lose access within 30 seconds."`)
}

func TestTeamPage_fleet_operator_control_gated_on_feature(t *testing.T) {
	members := []TeamMemberView{
		{MembershipID: 1, UserID: 10, Email: "op@example.com", Role: "member", FleetOperator: false},
		{MembershipID: 2, UserID: 11, Email: "boss@example.com", Role: "admin", FleetOperator: true},
	}

	off := renderToString(t, TeamPage(TeamView{TenantID: 42, CSRFToken: "tok", Members: members, FleetEnabled: false}))
	assert.NotContains(t, off, "/roles\"", "fleet-operator control hidden when feature off")
	assert.NotContains(t, off, "Fleet access")

	on := renderToString(t, TeamPage(TeamView{TenantID: 42, CSRFToken: "tok", Members: members, FleetEnabled: true}))
	assert.Contains(t, on, "Fleet access")
	assert.Contains(t, on, "/team/members/10/roles\"")
	assert.Contains(t, on, "Grant fleet operator")
	assert.Contains(t, on, "/team/members/11/roles\"")
	assert.Contains(t, on, "Fleet operator")
}

func TestRateLimitsPage_api_form_platform_admin_only(t *testing.T) {
	base := RateLimitsView{
		UserEmail: "a@example.com", TenantID: 5, CSRFToken: "tok",
		APIDefaultRate: 60, APIDefaultBurst: 60,
		ConnectionDefaultSustained: 50_000, ConnectionDefaultCeiling: 100_000,
		DefaultInviterHour: 10, DefaultDomainDay: 100,
		Projects: []ProjectInviteLimitView{{ProjectID: 7, ProjectName: "arcade"}},
	}

	admin := base
	admin.IsPlatformAdmin = true
	adminHTML := renderToString(t, RateLimitsPage(admin))
	assert.Contains(t, adminHTML, `/tenants/5/rate-limits/api"`)
	assert.Contains(t, adminHTML, `/tenants/5/rate-limits/connections"`)
	assert.Contains(t, adminHTML, "Save API limit")
	assert.Contains(t, adminHTML, "Save connection limit")
	assert.Contains(t, adminHTML, `/tenants/5/rate-limits/projects/7/invites"`)

	tenantAdmin := base
	tenantAdmin.IsPlatformAdmin = false
	taHTML := renderToString(t, RateLimitsPage(tenantAdmin))
	assert.NotContains(t, taHTML, "Save API limit", "tenant admin can't edit the API ceiling")
	assert.NotContains(t, taHTML, "Save connection limit", "tenant admin can't edit the connection ceiling")
	assert.Contains(t, taHTML, "Only platform admins")
	// Tenant admins still get the per-project invite quota forms.
	assert.Contains(t, taHTML, `/tenants/5/rate-limits/projects/7/invites"`)
}

func TestRateLimitsPage_env_connection_cap_is_visible_and_disables_override_form(t *testing.T) {
	html := renderToString(t, RateLimitsPage(RateLimitsView{
		TenantID: 5, CSRFToken: "tok", IsPlatformAdmin: true,
		ConnectionEnvMax:           25_000,
		ConnectionDefaultSustained: 50_000, ConnectionDefaultCeiling: 100_000,
	}))

	assert.Contains(t, html, "REALTIME_MAX_PER_TENANT")
	assert.Contains(t, html, "25,000")
	assert.NotContains(t, html, "Save connection limit")
}

func TestProjectsPage_hides_fleet_actions_without_read_facts(t *testing.T) {
	vm := ProjectsView{
		UserEmail: "alice@example.com",
		TenantID:  42,
		CSRFToken: "tok",
		Projects:  []ProjectOption{{ID: 7, Name: "arcade-prod"}},
	}
	html := renderToString(t, ProjectsPage(vm))
	assert.NotContains(t, html, `/projects/7/fleets"`)
	assert.NotContains(t, html, `/projects/7/allocations"`)
}

func TestProjectsPage_shows_fleet_actions_with_read_facts(t *testing.T) {
	vm := ProjectsView{
		UserEmail:      "alice@example.com",
		TenantID:       42,
		CSRFToken:      "tok",
		Projects:       []ProjectOption{{ID: 7, Name: "arcade-prod"}},
		FleetRead:      map[int64]bool{7: true},
		AllocationRead: map[int64]bool{7: true},
	}
	html := renderToString(t, ProjectsPage(vm))
	assert.Contains(t, html, `/projects/7/fleets"`)
	assert.Contains(t, html, `/projects/7/allocations"`)
}

func TestProjectReadFacts_should_hide_fleet_pages_from_a_tenant_admin(t *testing.T) {
	cases := []struct {
		name    string
		role    string
		fleetOn bool
		want    bool
	}{
		{"should_deny_a_tenant_admin", "admin", true, false},
		{"should_allow_an_owner", "owner", true, true},
		{"should_deny_an_owner_when_fleet_is_off", "owner", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth, err := rbac.NewMemoryAuthorizer()
			require.NoError(t, err)
			require.NoError(t, auth.SetControlPanelMembershipRole(5, 1, tc.role))
			h := &Handler{rbac: auth, cfg: Config{FleetEnabled: tc.fleetOn}}
			ctx := h.sessionContext(context.Background(), controlPanelSession{User: controlPanelUser{ID: 5}})

			fleet, alloc := h.projectFleetReads(ctx, 1, []ProjectOption{{ID: 7}})

			assert.Equal(t, []bool{tc.want, tc.want}, []bool{fleet[7], alloc[7]})
		})
	}
}

func TestProjectsPage_RendersFlashMessage(t *testing.T) {
	html := renderToString(t, ProjectsPage(ProjectsView{
		UserEmail: "alice@example.com",
		TenantID:  42,
		Message:   "Game Project \"arcade-prod\" created.",
	}))
	assert.Contains(t, html, `class="flash-success"`)
	assert.Contains(t, html, `Game Project &#34;arcade-prod&#34; created.`)
}

func TestNewProjectPage_RendersFormWithCSRFAndCancelLink(t *testing.T) {
	html := renderToString(t, NewProjectPage(NewProjectView{
		UserEmail: "alice@example.com",
		CSRFToken: "tok-xyz",
		TenantID:  42,
	}))
	assert.Contains(t, html, `action="/v1/control-panel/tenants/42/projects"`)
	assert.Contains(t, html, `<input type="hidden" name="_csrf" value="tok-xyz">`)
	assert.Contains(t, html, `href="/v1/control-panel/tenants/42/projects"`, "cancel link returns to list")
}

func TestNewProjectPage_RendersFieldErrorAndPreservesInput(t *testing.T) {
	html := renderToString(t, NewProjectPage(NewProjectView{
		UserEmail:   "alice@example.com",
		TenantID:    42,
		Name:        "arcade prod",
		FieldErrors: map[string]string{"name": "Game Project name is required"},
	}))
	assert.Contains(t, html, "Game Project name is required")
	assert.Contains(t, html, `value="arcade prod"`)
}

func TestAPIKeysPage_HasNewAPIKeyButtonInHeader(t *testing.T) {
	html := renderToString(t, APIKeysPage(APIKeysView{
		UserEmail: "alice@example.com",
		TenantID:  42,
	}))
	assert.Contains(t, html, `href="/v1/control-panel/tenants/42/api-keys/new"`)
	assert.Contains(t, html, "+ New API key")
	assert.NotContains(t, html, "create-toggle", "the inline create-toggle moved to its own page")
}

func TestNewAPIKeyPage_RendersProjectSelectAndPreservesSelection(t *testing.T) {
	html := renderToString(t, NewAPIKeyPage(NewAPIKeyView{
		UserEmail: "alice@example.com",
		CSRFToken: "tok",
		TenantID:  42,
		Projects: []ProjectOption{
			{ID: 1, Name: "arcade-prod"},
			{ID: 2, Name: "arcade-staging"},
		},
		ProjectID: "2",
		Label:     "ci-key",
	}))
	assert.Contains(t, html, `action="/v1/control-panel/tenants/42/api-keys"`)
	assert.Contains(t, html, `<option value="2" selected>arcade-staging</option>`)
	assert.Contains(t, html, `<option value="1">arcade-prod</option>`)
	assert.Contains(t, html, `value="ci-key"`)
}

func TestNewAPIKeyPage_KeyTypeSelector(t *testing.T) {
	cases := []struct {
		name              string
		view              NewAPIKeyView
		publishableActive bool
		secretActive      bool
	}{
		{
			name: "publishable_default_when_keytype_unset",
			view: NewAPIKeyView{TenantID: 1, KeyType: ""},
			// Empty falls through to publishable-selected branch.
			publishableActive: true,
			secretActive:      false,
		},
		{
			name:              "publishable_explicit",
			view:              NewAPIKeyView{TenantID: 1, KeyType: "publishable"},
			publishableActive: true,
			secretActive:      false,
		},
		{
			name:              "secret_explicit",
			view:              NewAPIKeyView{TenantID: 1, KeyType: "secret"},
			publishableActive: false,
			secretActive:      true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			html := renderToString(t, NewAPIKeyPage(tc.view))
			assert.Contains(t, html, `name="key_type"`, "form must include key_type input")
			if tc.publishableActive {
				assert.Contains(t, html, `name="key_type" value="publishable" checked`)
			}
			if tc.secretActive {
				assert.Contains(t, html, `name="key_type" value="secret" checked`)
			}
		})
	}
}

func TestNewTenantPage_HasCSRFHeaderForHTMX(t *testing.T) {
	html := renderToString(t, NewTenantPage(NewTenantView{
		UserEmail: "bob@example.com",
		CSRFToken: "tok-xyz",
	}))
	assert.Contains(t, html, "hx-post=")
	assert.Contains(t, html, "hx-headers=")
	assert.Contains(t, html, "X-CSRF-Token")
	assert.Contains(t, html, "tok-xyz")
}

func TestFormErrorFragment_RendersAlertRole(t *testing.T) {
	html := renderToString(t, FormErrorFragment("nope"))
	assert.Contains(t, html, `role="alert"`)
	assert.Contains(t, html, ">nope<")
}

func TestErrorAlert_RendersWhenMessagePresent(t *testing.T) {
	html := renderToString(t, errorAlert("boom"))
	assert.Contains(t, html, `<p role="alert">boom</p>`)
}

func TestErrorAlert_RendersNothingWhenEmpty(t *testing.T) {
	html := renderToString(t, errorAlert(""))
	assert.Empty(t, html)
}

func TestFlashSuccess_RendersWhenMessagePresent(t *testing.T) {
	html := renderToString(t, flashSuccess("saved"))
	assert.Contains(t, html, `<p class="flash-success">saved</p>`)
}

func TestFlashSuccess_RendersNothingWhenEmpty(t *testing.T) {
	html := renderToString(t, flashSuccess(""))
	assert.Empty(t, html)
}

func TestNewAPIKeyPage_MarksSelectedKeyType(t *testing.T) {
	html := renderToString(t, NewAPIKeyPage(NewAPIKeyView{
		KeyType: "secret",
	}))
	assert.Contains(t, html, `name="key_type" value="secret" checked`)
	assert.NotContains(t, html, `<option value="publishable" selected>`)
}

func TestInviteTeamPage_MarksSelectedRoleOnce(t *testing.T) {
	html := renderToString(t, InviteTeamPage(InviteTeamView{
		Role: "tenant_member",
	}))
	// The invite form has a single <select>, so exactly one option is selected.
	assert.Equal(t, 1, strings.Count(html, " selected"))
	assert.Contains(t, html, `<option value="tenant_member" selected>`)
}

func TestSetupTokenPage_should_point_to_the_logs_when_output_is_log(t *testing.T) {
	html := renderToString(t, SetupTokenPage(SetupTokenView{}))

	assert.Contains(t, html, "GG Scale bootstrap token:")
}

func TestSetupTokenPage_should_name_the_log_output_setting_when_output_is_log(t *testing.T) {
	html := renderToString(t, SetupTokenPage(SetupTokenView{}))

	assert.Contains(t, html, "CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log")
}

func TestSetupTokenPage_should_name_the_file_when_output_is_file(t *testing.T) {
	html := renderToString(t, SetupTokenPage(SetupTokenView{TokenFilePath: "/run/ggscale/bootstrap.token"}))

	assert.Contains(t, html, "<code>/run/ggscale/bootstrap.token</code>")
}

func TestSetupTokenPage_should_not_point_to_the_logs_when_output_is_file(t *testing.T) {
	html := renderToString(t, SetupTokenPage(SetupTokenView{TokenFilePath: "/run/ggscale/bootstrap.token"}))

	assert.NotContains(t, html, "GG Scale bootstrap token:")
}

func TestSetupTokenPage_should_say_to_set_up_with_one_app_host(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "log output", path: ""},
		{name: "file output", path: "/run/ggscale/bootstrap.token"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			html := renderToString(t, SetupTokenPage(SetupTokenView{TokenFilePath: tc.path}))

			assert.Contains(t, html, "one app host")
		})
	}
}

func TestSetupAdminPage_DoesNotShowTokenFilePath(t *testing.T) {
	html := renderToString(t, SetupAdminPage(SetupAdminView{Token: "abc"}))
	assert.NotContains(t, html, "CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE")
}

func TestPlayerDetail_renders_typed_remote_addrs_with_badges(t *testing.T) {
	html := renderToString(t, PlayerDetailPage(PlayerDetailView{
		Player: PlayerView{
			ID:        3,
			AccountID: "9f1c2d3e-0000-0000-0000-000000000000",
			RemoteAddrs: []RemoteAddrView{
				{TypeLabel: "LAN IP", ScopeLabel: "LAN", Address: "192.168.1.4:9000"},
				{TypeLabel: "DNS name", Address: "example.com:7777"},
			},
		},
	}))

	assert.Contains(t, html, "LAN IP")
	assert.Contains(t, html, "192.168.1.4:9000")
	assert.Contains(t, html, `<span class="badge">LAN</span>`)
	assert.Contains(t, html, "example.com:7777")
}

func TestAPIKeysPage_should_show_key_type_for_each_key(t *testing.T) {
	html := renderToString(t, APIKeysPage(APIKeysView{
		TenantID: 1,
		Keys: []APIKeyView{
			{ID: 1, Label: "client key", KeyType: "publishable"},
			{ID: 2, Label: "server key", KeyType: "secret"},
		},
	}))

	assert.Contains(t, html, `<th role="columnheader">Type</th>`)
	assert.Contains(t, html, "Publishable")
	assert.Contains(t, html, "Secret")
}

func TestAppLayout_should_render_admin_menu_from_session_on_every_page(t *testing.T) {
	h := &Handler{}
	// HelpPage builds AppNav without IsPlatformAdmin — the session in the
	// request context must still make the Admin section render.
	adminCtx := h.sessionContext(context.Background(), controlPanelSession{
		User: controlPanelUser{Email: "admin@example.com", IsPlatformAdmin: true},
	})
	var buf bytes.Buffer
	require.NoError(t, HelpPage(HelpView{UserEmail: "admin@example.com"}).Render(adminCtx, &buf))
	assert.Contains(t, buf.String(), `<p class="nav-group">Admin</p>`)

	memberCtx := h.sessionContext(context.Background(), controlPanelSession{
		User: controlPanelUser{Email: "member@example.com"},
	})
	buf.Reset()
	require.NoError(t, HelpPage(HelpView{UserEmail: "member@example.com"}).Render(memberCtx, &buf))
	assert.NotContains(t, buf.String(), `<p class="nav-group">Admin</p>`)
}

func TestRateLimitsPage_should_show_tenant_name_in_breadcrumb(t *testing.T) {
	var buf bytes.Buffer
	ctx := withPageScope(context.Background(), pageScope{TenantID: 7, TenantName: "Acme Games"})

	require.NoError(t, RateLimitsPage(RateLimitsView{TenantID: 7}).Render(ctx, &buf))

	assert.Contains(t, buf.String(), `>Acme Games</a>`)
}

func TestServerSettingsPage_should_hide_mail_network_and_control_panel_rows(t *testing.T) {
	html := renderToString(t, ServerSettingsPage(ServerSettingsView{
		Snapshot: ServerSettingsSnapshot{Env: "prod", PlayersEnabled: true},
	}))

	assert.NotContains(t, html, "<h2>Mail</h2>")
	assert.NotContains(t, html, "Network &amp; secrets")
	assert.NotContains(t, html, "<dt>Control panel</dt>")
	assert.Contains(t, html, "<dt>Players</dt>")
	assert.Contains(t, html, "<dt>Fleet</dt>")
	assert.Contains(t, html, "<dt>P2P relay</dt>")
}

func TestServerSettingsPage_should_show_leaderboard_limit_with_management_api_off(t *testing.T) {
	html := renderToString(t, ServerSettingsPage(ServerSettingsView{
		Snapshot: ServerSettingsSnapshot{LeaderboardMaxPerProject: 25},
	}))

	assert.Contains(t, html, "<dt>Leaderboards per Game Project</dt><dd>25</dd>")
}

func TestServerSettingsPage_should_show_the_management_token_cache_ttl(t *testing.T) {
	html := renderToString(t, ServerSettingsPage(ServerSettingsView{
		Snapshot: ServerSettingsSnapshot{FeatureManagementAPIEnabled: true, ManagementTokenCacheTTL: 2 * time.Second, ManagementTokenCacheMaxEntries: 10000},
	}))

	assert.Contains(t, html, "<dt>Token cache time</dt><dd>2s</dd>")
	assert.Contains(t, html, "<dt>Token cache entries</dt><dd>10000</dd>")
}

func TestServerSettingsPage_should_show_the_allocation_max_capacity(t *testing.T) {
	html := renderToString(t, ServerSettingsPage(ServerSettingsView{
		Snapshot: ServerSettingsSnapshot{FleetAllocationMaxCapacity: 100},
	}))

	assert.Contains(t, html, "<dt>Allocation maximum capacity</dt><dd>100</dd>")
}

func TestServerSettingsPage_should_show_the_live_allocation_cap(t *testing.T) {
	html := renderToString(t, ServerSettingsPage(ServerSettingsView{
		Snapshot: ServerSettingsSnapshot{FleetMaxLiveAllocationsPerProject: 100},
	}))

	assert.Contains(t, html, "<dt>Live allocations per Game Project</dt><dd>100</dd>")
}

func TestServerSettingsPage_agones_project_isolation(t *testing.T) {
	cases := []struct {
		name        string
		fleetOn     bool
		backend     string
		isolation   bool
		wantBadge   string
		wantWarning bool
	}{
		{"should_warn_when_agones_runs_without_isolation", true, "plugin:agones", false, "badge-revoked\">off", true},
		{"should_not_warn_when_isolation_is_on", true, "plugin:agones", true, "badge-active\">on", false},
		{"should_not_warn_for_a_plugin_backend", true, "plugin:demo", false, "badge-revoked\">off", false},
		{"should_not_warn_when_the_fleet_switch_is_off", false, "plugin:agones", false, "badge-revoked\">off", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			html := renderToString(t, ServerSettingsPage(ServerSettingsView{
				Snapshot: ServerSettingsSnapshot{FeatureFleetEnabled: tc.fleetOn, FleetBackend: tc.backend, AgonesProjectIsolation: tc.isolation},
			}))

			assert.Equal(t, []bool{true, tc.wantWarning},
				[]bool{strings.Contains(html, "<dt>Agones project isolation</dt><dd><span class=\"badge "+tc.wantBadge),
					strings.Contains(html, "Agones project isolation is off.")})
		})
	}
}

func TestTenantSettingsPage_should_render_feature_grants_as_table(t *testing.T) {
	html := renderToString(t, TenantSettingsPage(TenantSettingsView{
		TenantID:        1,
		TenantName:      "Acme",
		IsPlatformAdmin: true,
		AdminFeatureGrants: []AdminFeatureGrantView{
			{Value: "relay", Label: "P2P relay", Enabled: true, EnvAllowed: true},
			{Value: "fleet", Label: "Dedicated servers", Enabled: false, EnvAllowed: false},
		},
	}))

	assert.Contains(t, html, `<th role="columnheader">Feature</th>`)
	assert.Contains(t, html, "P2P relay")
	assert.Contains(t, html, ">Disable</button>")
	assert.Contains(t, html, "server switch off")
	assert.Contains(t, html, `class="contrast outline btn-inline">Disable</button>`)
}

func TestInviteTeamPage_should_explain_roles_at_selection(t *testing.T) {
	html := renderToString(t, InviteTeamPage(InviteTeamView{TenantID: 1}))

	assert.Contains(t, html, ">Tenant admin</option>")
	assert.Contains(t, html, ">Tenant member</option>")
	assert.Contains(t, html, "Tenant admins manage the Game Projects, API keys, players, and settings")
	assert.Contains(t, html, "Tenant members can sign in but cannot open Account Tenant pages")
}

func TestInviteTeamPage_should_say_only_an_owner_manages_the_team(t *testing.T) {
	html := renderToString(t, InviteTeamPage(InviteTeamView{TenantID: 1}))

	assert.Contains(t, html, "Only an owner can invite and remove teammates")
}

func TestHelpPage_should_say_only_an_owner_manages_the_team(t *testing.T) {
	html := renderToString(t, HelpPage(HelpView{}))

	assert.Contains(t, html, "Only an owner can invite and remove teammates")
}

func TestRoleExplanation_should_say_only_an_owner_manages_the_team(t *testing.T) {
	h := &Handler{cfg: Config{BaseURL: "https://example.com"}}

	admin := h.roleExplanation(roleInviteTenantAdmin)

	assert.Contains(t, admin, "Only an owner can invite and remove teammates")
}

func TestRoleExplanation_should_send_a_member_to_the_owner_for_the_admin_role(t *testing.T) {
	h := &Handler{cfg: Config{BaseURL: "https://example.com"}}

	member := h.roleExplanation(roleInviteTenantMember)

	assert.Contains(t, member, "Ask the tenant owner for the admin role")
}

func TestHelpPage_should_document_team_roles(t *testing.T) {
	html := renderToString(t, HelpPage(HelpView{}))

	assert.Contains(t, html, `id="roles"`)
	assert.Contains(t, html, "<dt>Account Tenant</dt>")
	assert.Contains(t, html, "<dt>Game Project</dt>")
	assert.Contains(t, html, "<dt>Tenant admin</dt>")
	assert.Contains(t, html, "Tenant admins manage the Game Projects, API keys, players, and settings")
	assert.Contains(t, html, "Tenant members can sign in but cannot open Account Tenant pages")
}

func TestRoleExplanation_uses_resource_names_and_preserves_role_names(t *testing.T) {
	h := &Handler{cfg: Config{BaseURL: "https://example.com"}}

	admin := h.roleExplanation(roleInviteTenantAdmin)
	member := h.roleExplanation(roleInviteTenantMember)

	assert.Contains(t, admin, "As a tenant admin")
	assert.Contains(t, admin, "the Game Projects, API keys, players, and settings of the Account Tenant")
	assert.Contains(t, member, "As a tenant member")
	assert.Contains(t, member, "cannot open Account Tenant pages")
}

func TestPlayerDetail_shows_placeholder_when_no_remote_addrs(t *testing.T) {
	html := renderToString(t, PlayerDetailPage(PlayerDetailView{
		Player: PlayerView{ID: 3, AccountID: "9f1c2d3e-0000-0000-0000-000000000000"},
	}))

	assert.Contains(t, html, "Remote addresses")
	assert.Contains(t, html, "—")
}

func TestPlayerDetail_should_show_the_ban_form_for_a_player_with_no_link_and_an_account_of_its_address(t *testing.T) {
	html := renderToString(t, PlayerDetailPage(PlayerDetailView{
		Player: PlayerView{ID: 3, AddressAccountID: "9f1c2d3e-0000-0000-0000-000000000000"},
	}))

	assert.Contains(t, html, "Ban account across Account Tenant")
}

func TestPlayerDetail_should_show_the_account_of_the_proven_email_next_to_the_link(t *testing.T) {
	const link, address = "9f1c2d3e-0000-0000-0000-000000000001", "9f1c2d3e-0000-0000-0000-000000000002"
	html := renderToString(t, PlayerDetailPage(PlayerDetailView{
		Player: PlayerView{ID: 3, AccountID: link, AddressAccountID: address},
	}))

	assert.Equal(t, []bool{true, true}, []bool{strings.Contains(html, link), strings.Contains(html, address)})
}

func TestPlayerDetail_should_show_no_ban_form_for_a_player_with_no_account(t *testing.T) {
	html := renderToString(t, PlayerDetailPage(PlayerDetailView{Player: PlayerView{ID: 3}}))

	assert.NotContains(t, html, "Ban account across Account Tenant")
}

func TestLayouts_should_show_legal_notice(t *testing.T) {
	tests := []struct {
		name string
		page templ.Component
	}{
		{name: "app layout", page: HomePage(HomeView{})},
		{name: "auth layout", page: LoginPage(LoginView{})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			html := renderToString(t, tt.page)

			assert.Contains(t, html, "Build W Solutions Foundation")
			assert.Contains(t, html, "GNU GPL v3")
		})
	}
}

func TestTemplates_should_not_show_ids_or_eyebrows_in_page_headers(t *testing.T) {
	files := []string{"templates.templ", "change_request_templates.templ", "signup_templates.templ"}
	for _, file := range files {
		src, err := os.ReadFile(file)
		require.NoError(t, err)

		for _, banned := range []string{`class="eyebrow"`, "Game Project #{", "Account Tenant #{"} {
			assert.NotContains(t, string(src), banned, file)
		}
	}
}

func TestBreadcrumb_should_link_names_only_when_page_scope_is_set(t *testing.T) {
	// Arrange
	page := ProjectSettingsPage(ProjectSettingsView{TenantID: 1, ProjectID: 2})
	scoped := withPageScope(context.Background(), pageScope{TenantID: 1, TenantName: "acme", ProjectID: 2, ProjectName: "game"})
	render := func(ctx context.Context) string {
		var buf bytes.Buffer
		require.NoError(t, page.Render(ctx, &buf))
		out := buf.String()
		start := strings.Index(out, `<nav class="breadcrumb"`)
		require.NotEqual(t, -1, start)
		end := strings.Index(out[start:], "</nav>")
		require.NotEqual(t, -1, end)
		return out[start : start+end]
	}

	// Act
	bare := render(context.Background())
	named := render(scoped)

	// Assert
	assert.Contains(t, bare, "Game Project settings")
	assert.NotContains(t, bare, "<a ")
	assert.Contains(t, named, `/tenants/1/projects">acme</a>`)
	assert.Contains(t, named, `/projects/2/settings">game</a>`)
}

// navHrefs returns the set of hrefs between the first start marker and the
// next end marker.
func navHrefs(t *testing.T, html, start, end string) map[string]bool {
	t.Helper()
	_, rest, ok := strings.Cut(html, start)
	require.True(t, ok, "missing %s", start)
	block, _, ok := strings.Cut(rest, end)
	require.True(t, ok, "missing %s after %s", end, start)
	hrefs := map[string]bool{}
	for _, m := range regexp.MustCompile(`href="([^"]+)"`).FindAllStringSubmatch(block, -1) {
		hrefs[m[1]] = true
	}
	return hrefs
}

func renderAppLayout(t *testing.T, ctx context.Context, nav AppNav) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, appLayout("Page", "owner@example.com", "tok", nav).Render(ctx, &buf))
	return buf.String()
}

func TestAppLayout_should_render_sidebar_and_drawer_with_same_links(t *testing.T) {
	h := &Handler{cfg: Config{FleetEnabled: true}}
	ctx := h.sessionContext(context.Background(), controlPanelSession{
		User: controlPanelUser{Email: "owner@example.com", IsPlatformAdmin: true},
	})
	ctx = withPageScope(ctx, pageScope{FleetRead: true, AllocationRead: true, MatchmakerRead: true})
	cp := "/v1/control-panel"
	tenant := cp + "/tenants/42"
	project := tenant + "/projects/7"
	want := map[string]bool{}
	for _, href := range []string{
		cp,
		tenant + "/projects", tenant + "/api-keys", tenant + "/team", tenant + "/settings", tenant + "/rate-limits",
		project + "/players", project + "/leaderboards", project + "/settings",
		project + "/fleets", project + "/allocations", project + "/matchmaker",
		cp + "/admin/users", cp + "/admin/tenant-signups", cp + "/admin/change-requests",
		cp + "/admin/player-accounts", cp + "/admin/team", cp + "/admin/settings",
		cp + "/help", cp + "/account/password",
	} {
		want[href] = true
	}

	html := renderAppLayout(t, ctx, AppNav{TenantID: 42, ProjectID: 7})

	sidebar := navHrefs(t, html, `<nav class="sidebar"`, `</nav>`)
	drawer := navHrefs(t, html, `<details class="nav-drawer">`, `</details>`)
	assert.Equal(t, []map[string]bool{want, want}, []map[string]bool{sidebar, drawer})
}

// navContext returns the context block of the first rendered nav copy.
func navContext(t *testing.T, html string) string {
	t.Helper()
	_, rest, ok := strings.Cut(html, `<div class="nav-context">`)
	require.True(t, ok, "missing nav-context")
	block, _, _ := strings.Cut(rest, `</div>`)
	return block
}

func contextEntry(caption, name string) string {
	return `<span class="nav-caption">` + caption + `</span> <span class="nav-name">` + name + `</span>`
}

func TestAppLayout_should_show_context_names_under_captions(t *testing.T) {
	ctx := withPageScope(context.Background(), pageScope{TenantID: 42, TenantName: "Studio A", ProjectID: 7, ProjectName: "Game B"})

	block := navContext(t, renderAppLayout(t, ctx, AppNav{TenantID: 42, ProjectID: 7}))

	assert.Equal(t, []bool{true, true}, []bool{
		strings.Contains(block, contextEntry("Account Tenant", "Studio A")),
		strings.Contains(block, contextEntry("Game Project", "Game B")),
	})
}

func TestAppLayout_should_fall_back_to_choice_labels_when_names_are_empty(t *testing.T) {
	block := navContext(t, renderAppLayout(t, context.Background(), AppNav{Active: navProjects, TenantID: 42}))

	assert.Equal(t, []bool{true, true}, []bool{
		strings.Contains(block, contextEntry("Account Tenant", "Unnamed Account Tenant")),
		strings.Contains(block, contextEntry("Game Project", "Choose a Game Project")),
	})
}

func TestAppLayout_should_name_all_tenants_when_no_tenant_is_open(t *testing.T) {
	block := navContext(t, renderAppLayout(t, context.Background(), AppNav{Active: navAccount}))

	assert.Contains(t, block, contextEntry("Account Tenant", "All Account Tenants"))
}

// The tenant list auto-scopes a single-tenant owner (HomeView.nav), but the
// page is still the list of all tenants.
func TestAppLayout_should_name_all_tenants_on_tenant_list_with_a_scoped_tenant(t *testing.T) {
	block := navContext(t, renderAppLayout(t, context.Background(), AppNav{Active: navTenants, TenantID: 42}))

	assert.Contains(t, block, contextEntry("Account Tenant", "All Account Tenants"))
}

func TestAppLayout_should_separate_caption_and_name_in_link_text(t *testing.T) {
	ctx := withPageScope(context.Background(), pageScope{TenantID: 42, TenantName: "Studio A", ProjectID: 7, ProjectName: "Game B"})
	block := navContext(t, renderAppLayout(t, ctx, AppNav{TenantID: 42, ProjectID: 7}))

	text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(block, "|")

	assert.Equal(t, []bool{true, true}, []bool{
		strings.Contains(text, "|Account Tenant| |Studio A|"),
		strings.Contains(text, "|Game Project| |Game B|"),
	})
}

func TestAppLayout_should_hide_project_context_link_without_a_tenant(t *testing.T) {
	block := navContext(t, renderAppLayout(t, context.Background(), AppNav{}))

	assert.NotContains(t, block, "Game Project")
}

func TestAppLayout_should_not_mark_context_entries_current_on_tenant_pages(t *testing.T) {
	ctx := withPageScope(context.Background(), pageScope{TenantID: 42, TenantName: "Studio A", ProjectID: 7, ProjectName: "Game B"})

	block := navContext(t, renderAppLayout(t, ctx, AppNav{Active: navPlayers, TenantID: 42, ProjectID: 7}))

	assert.NotContains(t, block, "aria-current")
}

func TestAppLayout_should_mark_all_tenants_entry_current_on_tenant_list(t *testing.T) {
	block := navContext(t, renderAppLayout(t, context.Background(), AppNav{Active: navTenants}))

	assert.Contains(t, block, `<a href="/v1/control-panel" aria-current="page">`+contextEntry("Account Tenant", "All Account Tenants")+`</a>`)
}

func TestAppLayout_should_keep_sign_out_as_a_csrf_post_form(t *testing.T) {
	html := renderAppLayout(t, context.Background(), AppNav{})

	_, rest, _ := strings.Cut(html, `<div class="nav-account">`)
	block, _, _ := strings.Cut(rest, `</form>`)
	assert.Equal(t, []bool{true, true}, []bool{
		strings.Contains(block, `<form method="post" action="/v1/control-panel/logout">`),
		strings.Contains(block, `name="_csrf" value="tok"`),
	})
}

func TestAppLayout_should_put_full_email_in_account_link_title(t *testing.T) {
	html := renderAppLayout(t, context.Background(), AppNav{})

	_, rest, _ := strings.Cut(html, `<div class="nav-account">`)
	assert.Contains(t, rest, `<a href="/v1/control-panel/account/password" title="owner@example.com"><span class="nav-caption">Account</span> <span class="nav-name">owner@example.com</span></a>`)
}

func TestBreadcrumb_should_wrap_tenant_and_project_in_scope_part(t *testing.T) {
	ctx := withPageScope(context.Background(), pageScope{TenantID: 1, TenantName: "acme", ProjectID: 2, ProjectName: "game"})
	var buf bytes.Buffer
	require.NoError(t, ProjectSettingsPage(ProjectSettingsView{TenantID: 1, ProjectID: 2}).Render(ctx, &buf))

	_, rest, _ := strings.Cut(buf.String(), `<span class="breadcrumb-scope">`)
	scope, _, _ := strings.Cut(rest, `</span>`)

	assert.Equal(t, []bool{true, true, true}, []bool{
		strings.Contains(scope, `>acme</a> / `),
		strings.Contains(scope, `>game</a> / `),
		strings.HasSuffix(scope, " / "),
	})
}

func TestPageTitles_should_not_use_old_product_spellings(t *testing.T) {
	cp, err := filepath.Glob("*.templ")
	require.NoError(t, err)
	pl, err := filepath.Glob("../players/*.templ")
	require.NoError(t, err)
	layoutCall := regexp.MustCompile(`@(appLayout|authLayout|playerLayout|playerAuthLayout)\("([^"]*)"`)

	var titles, bad []string
	for _, f := range append(cp, pl...) {
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		for _, m := range layoutCall.FindAllStringSubmatch(string(src), -1) {
			titles = append(titles, m[2])
			if strings.Contains(m[2], "ggscale") || strings.Contains(m[2], "gg-scale") {
				bad = append(bad, f+": "+m[2])
			}
		}
	}

	require.Greater(t, len(titles), 40, "the scan found the layout calls")
	assert.Empty(t, bad)
}

var (
	tableTag = regexp.MustCompile(`<table[\s>][^>]*`)
	cellTag  = regexp.MustCompile(`<td[\s>][^>]*`)
	// tablePartTag matches the opening tag of every table part.
	tablePartTag = regexp.MustCompile(`<(table|thead|tbody|tr|th|td)[\s>][^>]*`)
)

// tablePartRoles maps each table part to the ARIA role that phone CSS needs:
// some browsers drop table semantics when the display of a table part changes.
var tablePartRoles = map[string]string{
	"table": "table", "thead": "rowgroup", "tbody": "rowgroup",
	"tr": "row", "th": "columnheader", "td": "cell",
}

// unlabeledCells returns the body cells that phone CSS cannot label: cells
// without data-label, other than a row's title (first or row-title) cell and
// its actions cell.
func unlabeledCells(html string) []string {
	var out []string
	for _, row := range strings.Split(html, "<tr")[1:] {
		for i, cell := range cellTag.FindAllString(row, -1) {
			if i == 0 || strings.Contains(cell, "row-title") || strings.Contains(cell, "actions-cell") || strings.Contains(cell, "data-label=") {
				continue
			}
			out = append(out, cell)
		}
	}
	return out
}

func TestTenantTables_should_stack_on_phones(t *testing.T) {
	revoked := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	limit := int64(5)
	pages := []struct {
		name string
		page templ.Component
	}{
		{"tenant list", HomePage(HomeView{Tenants: []TenantView{{ID: 1, Name: "Acme", Role: "owner"}}})},
		{"projects", ProjectsPage(ProjectsView{TenantID: 1, Projects: []ProjectOption{{ID: 2, Name: "arcade"}}})},
		{"api keys", APIKeysPage(APIKeysView{TenantID: 1, Keys: []APIKeyView{{ID: 1, Label: "live"}, {ID: 2, Label: "old", RevokedAt: &revoked}}})},
		{"team", TeamPage(TeamView{
			TenantID: 1, FleetEnabled: true,
			Members: []TeamMemberView{{MembershipID: 1, UserID: 10, Email: "a@example.com", Role: "owner"}},
			Pending: []PendingInviteView{{ID: 1, Email: "b@example.com", Role: "admin"}},
		})},
		{"tenant settings", TenantSettingsPage(TenantSettingsView{
			TenantID: 1, IsPlatformAdmin: true,
			AdminFeatureGrants: []AdminFeatureGrantView{{Value: "relay", Label: "P2P relay", Enabled: true, EnvAllowed: true}},
		})},
		{"tenant plan", TenantSettingsPage(TenantSettingsView{
			Tab: settingsTabPlan, TenantID: 1,
			ChangeRequests: []ChangeRequestView{{Kind: "feature", Detail: "matchmaker", Status: "pending"}},
		})},
		{"rate limits", RateLimitsPage(RateLimitsView{TenantID: 1, QuotaOverrides: []QuotaOverrideRowView{{Axis: "players", Label: "Players", Override: &limit}}})},
	}
	for _, p := range pages {
		t.Run("should_label_every_cell_on_"+strings.ReplaceAll(p.name, " ", "_"), func(t *testing.T) {
			html := renderToString(t, p.page)
			require.NotEmpty(t, cellTag.FindAllString(html, -1))

			assert.Empty(t, unlabeledCells(html))
		})
		t.Run("should_use_the_shared_table_class_on_"+strings.ReplaceAll(p.name, " ", "_"), func(t *testing.T) {
			html := renderToString(t, p.page)
			tables := tableTag.FindAllString(html, -1)
			require.NotEmpty(t, tables)

			for _, table := range tables {
				assert.Contains(t, table, "data-table")
			}
		})
		t.Run("should_set_table_roles_on_"+strings.ReplaceAll(p.name, " ", "_"), func(t *testing.T) {
			html := renderToString(t, p.page)
			parts := tablePartTag.FindAllStringSubmatch(html, -1)
			require.NotEmpty(t, parts)

			var missing []string
			for _, part := range parts {
				if !strings.Contains(part[0], `role="`+tablePartRoles[part[1]]+`"`) {
					missing = append(missing, part[0])
				}
			}
			assert.Empty(t, missing)
		})
	}
}

// stackingTable matches a whole table that stacks on phones (.data-table or .token-table).
var stackingTable = regexp.MustCompile(`(?s)<table[\s>][^>]*(?:data-table|token-table).*?</table>`)

func TestProjectTables_should_stack_on_phones(t *testing.T) {
	when := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	revisions := []RevisionView{{Revision: 2, Source: "control panel", Actor: "a@example.com"}, {Revision: 1, Source: "mcp", Actor: "b@example.com"}}
	pages := []struct {
		name string
		page templ.Component
	}{
		{"players", PlayersPage(PlayersView{TenantID: 1, ProjectID: 2, Players: []PlayerView{{ID: 1, Email: "a@example.com", ExternalID: "ext-1"}}})},
		{"leaderboards", LeaderboardsListPage(LeaderboardsListView{
			TenantID: 1, ProjectID: 2,
			Leaderboards: []LeaderboardRowView{{ID: 1, Name: "weekly", SortOrder: "desc"}},
			Deleted:      []projectadmin.DeletedLeaderboard{{ID: 2, Name: "old", DeletedAt: when}},
		})},
		{"leaderboard detail", EditLeaderboardPage(LeaderboardFormView{TenantID: 1, ProjectID: 2, LeaderboardID: 1, Revisions: revisions})},
		{"remote config", ProjectSettingsPage(ProjectSettingsView{Tab: settingsTabRemoteConfig, TenantID: 1, ProjectID: 2, RemoteConfigRevisions: revisions})},
		{"management tokens", ManagementTokensPage(ManagementTokensView{
			TenantID: 1, ProjectID: 2,
			Tokens: []ManagementTokenRowView{{ID: 1, Label: "agent", Hint: "abcd", Access: "read only"}},
			Access: []AccessRowView{{Name: "config", Label: "Remote config", HasWrite: true, CanRead: true}},
		})},
		{"fleets", FleetsListPage(FleetsListView{
			TenantID: 1, ProjectID: 2, Enabled: true,
			Fleets:        []FleetRowView{{ID: 1, Name: "ranked", Backend: "plugin:agones"}},
			DeletedFleets: []FleetRowView{{ID: 2, Name: "old", Backend: "plugin:agones"}},
		})},
		{"allocations", FleetPage(FleetView{TenantID: 1, ProjectID: 2, Enabled: true, Allocations: []AllocationView{{ID: 1, Status: "ready"}}})},
		{"allocation detail", FleetDetailPage(FleetDetailView{TenantID: 1, ProjectID: 2, Events: []EventView{{ID: 1, Status: "ready"}}})},
		{"matchmaker", MatchmakerQueuePage(MatchmakerQueueView{TenantID: 1, ProjectID: 2, Buckets: []MatchmakerBucketView{{Mode: "fleet", Region: "eu"}}})},
		{"fleet backends", FleetBackendsPage(FleetBackendsView{TenantID: 1, Enabled: true, Backends: []BackendRowView{{Name: "plugin:agones", AllocationCount: 3}}})},
	}
	for _, p := range pages {
		name := strings.ReplaceAll(p.name, " ", "_")
		t.Run("should_label_every_cell_on_"+name, func(t *testing.T) {
			tables := stackingTable.FindAllString(renderToString(t, p.page), -1)
			require.NotEmpty(t, tables)

			assert.Empty(t, unlabeledCells(strings.Join(tables, "")))
		})
		t.Run("should_use_the_shared_table_class_on_"+name, func(t *testing.T) {
			tables := tableTag.FindAllString(renderToString(t, p.page), -1)
			require.NotEmpty(t, tables)

			for _, table := range tables {
				// The token access matrix is a grid of radios, not a list: it stays a table on phones.
				if !strings.Contains(table, "access-table") {
					assert.Contains(t, table, "data-table")
				}
			}
		})
		t.Run("should_set_table_roles_on_"+name, func(t *testing.T) {
			tables := stackingTable.FindAllString(renderToString(t, p.page), -1)
			parts := tablePartTag.FindAllStringSubmatch(strings.Join(tables, ""), -1)
			require.NotEmpty(t, parts)

			var missing []string
			for _, part := range parts {
				if !strings.Contains(part[0], `role="`+tablePartRoles[part[1]]+`"`) {
					missing = append(missing, part[0])
				}
			}
			assert.Empty(t, missing)
		})
	}
}

func TestAdminTables_should_stack_on_phones(t *testing.T) {
	when := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	pages := []struct {
		name string
		page templ.Component
	}{
		{"platform team", PlatformTeamPage(PlatformTeamView{
			Admins:  []TeamMemberView{{UserID: 1, Email: "a@example.com"}},
			Pending: []PendingInviteView{{ID: 1, Email: "b@example.com", ExpiresAt: when}},
		})},
		{"users", PlatformUsersPage(PlatformUsersView{
			Users: []UserView{{ID: 1, Email: "a@example.com"}, {ID: 2, Email: "b@example.com", DisabledAt: when}, {ID: 3, Email: "c@example.com", IsSelf: true}},
			Total: 3,
		})},
		{"player accounts", PlayerAccountsPage(PlayerAccountsView{Accounts: []PlayerAccountView{{ID: "1", Email: "a@example.com", CreatedAt: when}}})},
		{"account detail", PlayerAccountDetailPage(PlayerAccountDetailView{ID: "1", Email: "a@example.com", Projects: []LinkedProjectView{{TenantID: 1, ProjectID: 2, ProjectName: "arcade", ExternalID: "ext-1"}}})},
	}
	for _, p := range pages {
		name := strings.ReplaceAll(p.name, " ", "_")
		t.Run("should_label_every_cell_on_"+name, func(t *testing.T) {
			tables := stackingTable.FindAllString(renderToString(t, p.page), -1)
			require.NotEmpty(t, tables)

			assert.Empty(t, unlabeledCells(strings.Join(tables, "")))
		})
		t.Run("should_use_the_shared_table_class_on_"+name, func(t *testing.T) {
			tables := tableTag.FindAllString(renderToString(t, p.page), -1)
			require.NotEmpty(t, tables)

			for _, table := range tables {
				assert.Contains(t, table, "data-table")
			}
		})
		t.Run("should_set_table_roles_on_"+name, func(t *testing.T) {
			tables := stackingTable.FindAllString(renderToString(t, p.page), -1)
			parts := tablePartTag.FindAllStringSubmatch(strings.Join(tables, ""), -1)
			require.NotEmpty(t, parts)

			var missing []string
			for _, part := range parts {
				if !strings.Contains(part[0], `role="`+tablePartRoles[part[1]]+`"`) {
					missing = append(missing, part[0])
				}
			}
			assert.Empty(t, missing)
		})
	}
}

func TestPlayersPage_should_wrap_an_email_only_before_the_at_sign(t *testing.T) {
	html := renderToString(t, PlayersPage(PlayersView{TenantID: 1, ProjectID: 2, Players: []PlayerView{{ID: 1, Email: "first.last@example.com"}}}))

	assert.Contains(t, html, `<td role="cell">first.last<wbr>@example.com</td>`)
}

func TestPlatformUsersPage_should_wrap_an_email_only_before_the_at_sign(t *testing.T) {
	html := renderToString(t, PlatformUsersPage(PlatformUsersView{Users: []UserView{{ID: 1, Email: "first.last@example.com"}}, Total: 1}))

	assert.Contains(t, html, `<td role="cell">first.last<wbr>@example.com</td>`)
}

func TestPlatformUsersPage_should_show_status_and_role_in_one_cell(t *testing.T) {
	html := renderToString(t, PlatformUsersPage(PlatformUsersView{Users: []UserView{{ID: 1, Email: "a@example.com", IsPlatformAdmin: true}}, Total: 1}))
	_, cell, _ := strings.Cut(html, `data-label="Status"`)
	cell, _, _ = strings.Cut(cell, "</td>")

	assert.Contains(t, cell, `badge badge-active">active</span> <span class="badge badge-role">platform admin</span>`)
}

func TestTables_should_wrap_an_email_only_before_the_at_sign(t *testing.T) {
	const email = "first.last@example.com"
	cases := []struct {
		name string
		page templ.Component
	}{
		{"team members", TeamPage(TeamView{TenantID: 1, Members: []TeamMemberView{{UserID: 1, Email: email}}})},
		{"team invites", TeamPage(TeamView{TenantID: 1, Pending: []PendingInviteView{{Email: email}}})},
		{"platform admins", PlatformTeamPage(PlatformTeamView{Admins: []TeamMemberView{{UserID: 1, Email: email}}})},
		{"platform invites", PlatformTeamPage(PlatformTeamView{Pending: []PendingInviteView{{Email: email}}})},
		{"player accounts", PlayerAccountsPage(PlayerAccountsView{Accounts: []PlayerAccountView{{ID: "1", Email: email}}})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			html := renderToString(t, tc.page)

			assert.Contains(t, html, `<td role="cell">first.last<wbr>@example.com</td>`)
		})
	}
}

// Screen readers announce a list and its item count; bare links give neither.
func TestSidebar_should_put_each_nav_group_in_a_list(t *testing.T) {
	html := renderToString(t, HomePage(HomeView{UserEmail: "admin@example.com", CSRFToken: "tok", IsPlatformAdmin: true}))

	assert.Contains(t, html, `<p class="nav-group">Admin</p><ul class="nav-list"><li><a href="/v1/control-panel/admin/users">`)
}
