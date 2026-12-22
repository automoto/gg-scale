package players

import (
	"context"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

func TestAccountHomePage_should_link_favicon(t *testing.T) {
	var sb strings.Builder

	err := AccountHomePage(AccountHomeView{Email: "p@example.com", CSRFToken: "tok"}).Render(context.Background(), &sb)

	require.NoError(t, err)
	assert.Contains(t, sb.String(), `rel="icon" type="image/svg+xml" href="/v1/assets/favicon.svg?v=`)
}

func TestAccountTwoFactorSetupPage_preserves_qr_data_uri(t *testing.T) {
	const qrDataURI = "data:image/png;base64,AAAA"
	var sb strings.Builder

	err := AccountTwoFactorSetupPage(AccountTwoFactorSetupView{QRDataURI: qrDataURI}).Render(context.Background(), &sb)

	require.NoError(t, err)
	assert.Contains(t, sb.String(), `src="`+qrDataURI+`"`)
	assert.NotContains(t, sb.String(), "about:invalid")
}

func renderPage(t *testing.T, c templ.Component) string {
	t.Helper()
	var sb strings.Builder
	require.NoError(t, c.Render(context.Background(), &sb))
	return sb.String()
}

func TestAccountPages_should_say_that_the_email_code_has_8_digits(t *testing.T) {
	pages := map[string]struct{ html, want string }{
		"signup": {renderPage(t, AccountSignupPage(AccountSignupView{})), "send an 8-digit code to verify your email."},
		"verify": {renderPage(t, AccountVerifyPage(AccountVerifyView{Email: "p@example.com"})), "We sent an 8-digit code to"},
	}
	for name, page := range pages {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, page.html, page.want)
		})
	}
}

func TestAccountVerifyPage_should_take_8_digits_in_the_code_input(t *testing.T) {
	html := renderPage(t, AccountVerifyPage(AccountVerifyView{Email: "p@example.com"}))

	assert.Contains(t, html, `name="code" type="text" inputmode="numeric" pattern="[0-9]{8}" maxlength="8"`)
}

// A code of an authenticator app has 6 digits. Only the email code has 8.
func TestAccountTwoFactorPages_should_keep_the_6_digit_text_of_the_authenticator_code(t *testing.T) {
	pages := map[string]string{
		"challenge": renderPage(t, AccountTwoFactorChallengePage(AccountTwoFactorChallengeView{})),
		"setup":     renderPage(t, AccountTwoFactorSetupPage(AccountTwoFactorSetupView{QRDataURI: "data:image/png;base64,AAAA"})),
	}
	for name, html := range pages {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, html, "6-digit code")
		})
	}
}

func TestFriendsPage_should_mark_friends_as_current(t *testing.T) {
	var sb strings.Builder

	err := FriendsPage(FriendsView{AccountEmail: "p@example.com", CSRFToken: "tok"}).Render(context.Background(), &sb)

	require.NoError(t, err)
	assert.Contains(t, sb.String(), `aria-current="page">Friends</a>`)
}

func TestConnectionAddressRows_maps_stored_slots(t *testing.T) {
	lan := "192.168.1.4:9000"
	dns := "nas.local"
	rows := connectionAddressRows(sqlcgen.GetPlayerAccountRemoteAddrsRow{
		RemoteAddrIpLan: &lan,
		RemoteAddrDns:   &dns,
	})

	require.Len(t, rows, 2)
	assert.Equal(t, "ip-lan", rows[0].Slot)
	assert.Equal(t, "LAN IP address", rows[0].TypeLabel)
	assert.Equal(t, "LAN only", rows[0].ScopeLabel)
	assert.Equal(t, "dns", rows[1].Slot)
	assert.Equal(t, "DNS name", rows[1].TypeLabel)
}

func TestAccountHomePage_shows_connection_address_summary_not_blank_inputs(t *testing.T) {
	vm := AccountHomeView{
		Email:           "p@example.com",
		CSRFToken:       "tok",
		RemoteAddrCount: 2,
	}
	var sb strings.Builder

	err := AccountHomePage(vm).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	assert.Contains(t, html, "Connection addresses")
	assert.Contains(t, html, "2 configured")
	assert.Contains(t, html, `/v1/players/account/remote-addrs`)
	assert.Contains(t, html, "Manage addresses")
	assert.NotContains(t, html, `name="addr_type_1"`)
	assert.NotContains(t, html, `name="addr_value_4"`)
}

func TestAccountHomePage_does_not_duplicate_nav_or_render_public_join_form(t *testing.T) {
	vm := AccountHomeView{
		Email:     "p@example.com",
		CSRFToken: "tok",
		Projects:  []LinkedProject{{ProjectName: "Abyssal Depths", ExternalID: "player-1"}},
	}
	var sb strings.Builder

	err := AccountHomePage(vm).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	assert.Contains(t, html, "Abyssal Depths")
	assert.Contains(t, html, "player-1")
	assert.NotContains(t, html, "Manage friends")
	assert.NotContains(t, html, "Two-factor authentication")
	assert.NotContains(t, html, "Join a game")
	assert.NotContains(t, html, `action="/v1/players/account/join"`)
	assert.NotContains(t, html, `name="project_id"`)
}

func TestAccountHomePage_should_offer_unlink_per_linked_project(t *testing.T) {
	vm := AccountHomeView{
		Email:     "p@example.com",
		CSRFToken: "tok",
		Projects:  []LinkedProject{{PlayerID: 42, ProjectName: "Abyssal Depths", ExternalID: "player-1"}},
	}
	var sb strings.Builder

	err := AccountHomePage(vm).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	// The home page links to a confirm page — no direct POST from the list.
	assert.Contains(t, html, `/v1/players/account/projects/42/unlink`)
	assert.Contains(t, html, "Unlink")
}

func TestUnlinkProjectPage_should_confirm_before_posting(t *testing.T) {
	var sb strings.Builder

	err := UnlinkProjectPage(UnlinkProjectView{
		AccountEmail: "p@example.com",
		CSRFToken:    "tok",
		PlayerID:     42,
		ProjectName:  "Abyssal Depths",
	}).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	assert.Contains(t, html, "Abyssal Depths")
	assert.Contains(t, html, `action="/v1/players/account/projects/42/unlink"`)
	assert.Contains(t, html, `name="_csrf"`)
	// Non-destructive copy: the player's game data is kept.
	assert.Contains(t, html, "data is kept")
	// Cancel path back to the account home.
	assert.Contains(t, html, `href="/v1/players/account/"`)
}

func TestConnectionAddressesPage_renders_empty_state_and_add_action(t *testing.T) {
	var sb strings.Builder

	err := ConnectionAddressesPage(ConnectionAddressesView{CSRFToken: "tok", CanAdd: true}).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	assert.Contains(t, html, "No connection addresses added")
	assert.Contains(t, html, `/v1/players/account/remote-addrs/new`)
}

func TestConnectionAddressesPage_remove_is_a_link_not_a_js_confirm(t *testing.T) {
	var sb strings.Builder

	err := ConnectionAddressesPage(ConnectionAddressesView{
		CSRFToken: "tok",
		Addresses: []ConnectionAddressView{{Slot: "dns", TypeLabel: "DNS name", Value: "nas.local"}},
	}).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	// The player UI ships no JS, so deletion must go through a confirmation
	// page (a GET link), never a data-confirm dialog that silently no-ops.
	assert.NotContains(t, html, "data-confirm")
	assert.Contains(t, html, `href="/v1/players/account/remote-addrs/dns/delete"`)
}

func TestConnectionAddressDeletePage_renders_confirm_form(t *testing.T) {
	var sb strings.Builder

	err := ConnectionAddressDeletePage(ConnectionAddressDeleteView{
		CSRFToken: "tok",
		Slot:      "dns",
		TypeLabel: "DNS name",
		Value:     "nas.local",
	}).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	assert.Contains(t, html, `action="/v1/players/account/remote-addrs/dns/delete"`)
	assert.Contains(t, html, "nas.local")
	assert.Contains(t, html, "Remove address")
	assert.Contains(t, html, `<input type="hidden" name="_csrf" value="tok">`)
}

func TestConnectionAddressFormPage_renders_edit_action(t *testing.T) {
	var sb strings.Builder

	err := ConnectionAddressFormPage(ConnectionAddressFormView{
		CSRFToken: "tok",
		Slot:      "dns",
		TypeValue: "dns",
		Value:     "nas.local",
		Editing:   true,
	}).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	assert.Contains(t, html, `action="/v1/players/account/remote-addrs/dns"`)
	assert.Contains(t, html, `value="nas.local"`)
	assert.Contains(t, html, `<option value="dns" selected>DNS name</option>`)
}

func TestLayouts_should_show_legal_notice(t *testing.T) {
	tests := []struct {
		name string
		page templ.Component
	}{
		{name: "player layout", page: AccountHomePage(AccountHomeView{})},
		{name: "player auth layout", page: AccountLoginPage(AccountLoginView{})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sb strings.Builder

			err := tt.page.Render(context.Background(), &sb)

			require.NoError(t, err)
			assert.Contains(t, sb.String(), "Build W Solutions Foundation")
			assert.Contains(t, sb.String(), "GNU GPL v3")
		})
	}
}

func TestFriendsPage_should_render_csrf_and_button_class_in_every_action_form(t *testing.T) {
	row := []FriendRow{{AccountID: "7", Email: "f@example.com"}}
	vm := FriendsView{
		CSRFToken:       "tok",
		Accepted:        row,
		IncomingPending: row,
		OutgoingPending: row,
		Blocked:         row,
	}
	var sb strings.Builder

	err := FriendsPage(vm).Render(context.Background(), &sb)

	require.NoError(t, err)
	html := sb.String()
	for _, form := range strings.Split(html, "<form")[1:] {
		assert.Contains(t, form, `name="_csrf" value="tok"`)
	}
	assert.Equal(t, 2, strings.Count(html, `class="contrast outline btn-inline">Block<`))
	assert.Equal(t, 1, strings.Count(html, `class="contrast outline btn-inline">Remove<`))
	assert.Equal(t, 1, strings.Count(html, `class="btn-inline">Accept<`))
	assert.Equal(t, 1, strings.Count(html, `class="secondary outline btn-inline">Decline<`))
	assert.Equal(t, 1, strings.Count(html, `class="secondary outline btn-inline">Cancel<`))
	assert.Equal(t, 1, strings.Count(html, `class="secondary outline btn-inline">Unblock<`))
}
