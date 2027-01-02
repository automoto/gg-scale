package controlpanel

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/rbac"
)

func accessRow(t *testing.T, rows []AccessRowView, name string) AccessRowView {
	t.Helper()
	for _, r := range rows {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no access row %q", name)
	return AccessRowView{}
}

func selections(rows []AccessRowView) map[string]string {
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.Selected
	}
	return out
}

func TestAccessOptions_should_disable_write_with_role_reason_when_no_write_scope_is_grantable(t *testing.T) {
	rows, _ := accessOptions([]string{managementtoken.ScopeKeysRead}, nil)

	got := accessRow(t, rows, "keys")

	assert.Equal(t, []any{true, false, reasonRole}, []any{got.CanRead, got.CanWrite, got.Reason})
}

func TestAccessOptions_should_disable_the_row_with_the_gate_reason(t *testing.T) {
	rows, _ := accessOptions(managementtoken.ScopeNames(), map[string]string{"keys": reasonSwitch})

	got := accessRow(t, rows, "keys")

	assert.Equal(t, []any{false, false, reasonSwitch}, []any{got.CanRead, got.CanWrite, got.Reason})
}

func TestAccessOptions_should_have_no_write_option_for_matchmaking(t *testing.T) {
	rows, _ := accessOptions(managementtoken.ScopeNames(), nil)

	got := accessRow(t, rows, "matchmaking")

	assert.Equal(t, []any{false, ""}, []any{got.HasWrite, got.Reason})
}

func riskyBox(t *testing.T, risky []RiskyBoxView, scope string) RiskyBoxView {
	t.Helper()
	for _, b := range risky {
		if b.Scope == scope {
			return b
		}
	}
	t.Fatalf("no risky box %q", scope)
	return RiskyBoxView{}
}

// players:write is a risky box, so the players row has no write option.
func TestAccessOptions_should_show_the_players_row_with_read_only(t *testing.T) {
	rows, _ := accessOptions(managementtoken.ScopeNames(), nil)

	got := accessRow(t, rows, "players")

	assert.Equal(t, []any{"Players (IDs and status)", true, false, ""}, []any{got.Label, got.CanRead, got.HasWrite, got.Reason})
}

func TestAccessOptions_should_disable_a_risky_box_when_the_creator_lacks_the_pair(t *testing.T) {
	cases := map[string][]string{
		managementtoken.ScopePlayersPII: {managementtoken.ScopePlayersRead},
		managementtoken.ScopeKeysSecret: {managementtoken.ScopeKeysRead, managementtoken.ScopeKeysRevoke},
	}
	for scope, grantable := range cases {
		t.Run(scope, func(t *testing.T) {
			_, risky := accessOptions(grantable, nil)

			assert.Equal(t, reasonRole, riskyBox(t, risky, scope).Reason)
		})
	}
}

func TestMissingDependency(t *testing.T) {
	cases := map[string]struct {
		scopes []string
		want   string
	}{
		"pii without players read":        {[]string{managementtoken.ScopePlayersPII}, "Needs read access to Players"},
		"allocations without fleets read": {[]string{managementtoken.ScopeAllocationsWrite}, "Needs read access to Fleets"},
		"invite without players read":     {[]string{managementtoken.ScopePlayersInvite, managementtoken.ScopePlayersPII}, "Needs read access to Players"},
		"invite without pii":              {[]string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersInvite}, "Needs access to player email and display name."},
		"invite with read and pii":        {[]string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersPII, managementtoken.ScopePlayersInvite}, ""},
		"revoke without keys read":        {[]string{managementtoken.ScopeKeysRevoke}, "Needs read access to API keys"},
		"pii with players read":           {[]string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersPII}, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := missingDependency(c.scopes)

			assert.True(t, (c.want == "") == (got == "") && strings.Contains(got, c.want), got)
		})
	}
}

func TestScopesFromAccessForm_should_give_pii_with_players_read(t *testing.T) {
	rows, risky := accessOptions(managementtoken.ScopeNames(), nil)

	got, err := scopesFromAccessForm(url.Values{"access_players": {"read"}, "risky": {managementtoken.ScopePlayersPII}}, rows, risky)
	require.NoError(t, err)

	assert.Equal(t, []string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersPII}, got)
}

func TestScopesFromAccessForm_should_refuse_pii_the_creator_cannot_give(t *testing.T) {
	rows, risky := accessOptions([]string{managementtoken.ScopePlayersRead}, nil)

	_, err := scopesFromAccessForm(url.Values{"access_players": {"read"}, "risky": {managementtoken.ScopePlayersPII}}, rows, risky)

	assert.Error(t, err)
}

func TestRiskyNotice_should_name_each_box_checked_from_the_link(t *testing.T) {
	rows, risky := accessOptions(managementtoken.ScopeNames(), nil)
	fillAccess(url.Values{"access_players": {"read"}, "risky": {managementtoken.ScopePlayersPII}}, rows, risky)

	got := riskyNotice(risky)

	pii, _ := managementtoken.Scope(managementtoken.ScopePlayersPII)
	assert.Equal(t, pii.Label, got)
}

func TestRiskyNotice_should_be_empty_when_no_box_is_checked(t *testing.T) {
	rows, risky := accessOptions(managementtoken.ScopeNames(), nil)
	fillAccess(url.Values{}, rows, risky)

	assert.Empty(t, riskyNotice(risky))
}

func TestScopesFromAccessForm(t *testing.T) {
	rows, risky := accessOptions([]string{
		managementtoken.ScopeConfigRead, managementtoken.ScopeConfigWrite, managementtoken.ScopeOriginsWrite,
		managementtoken.ScopeKeysRead, managementtoken.ScopeMatchmakingRead,
	}, nil)
	cases := []struct {
		name    string
		form    url.Values
		want    []string
		refused bool
	}{
		{name: "should_give_nothing_for_absent_fields", form: url.Values{}, want: []string{}},
		{name: "should_give_read_and_write_scopes_for_write", form: url.Values{"access_config": {"write"}},
			want: []string{managementtoken.ScopeConfigRead, managementtoken.ScopeConfigWrite, managementtoken.ScopeOriginsWrite}},
		{name: "should_give_read_scope_for_read", form: url.Values{"access_keys": {"read"}}, want: []string{managementtoken.ScopeKeysRead}},
		{name: "should_refuse_a_disabled_write", form: url.Values{"access_keys": {"write"}}, refused: true},
		{name: "should_refuse_a_disabled_read", form: url.Values{"access_leaderboards": {"read"}}, refused: true},
		{name: "should_refuse_write_on_a_row_without_write", form: url.Values{"access_matchmaking": {"write"}}, refused: true},
		{name: "should_refuse_an_unknown_value", form: url.Values{"access_config": {"admin"}}, refused: true},
		{name: "should_refuse_a_normal_scope_as_risky", form: url.Values{"risky": {managementtoken.ScopeConfigWrite}}, refused: true},
		{name: "should_refuse_an_unknown_risky_scope", form: url.Values{"risky": {"tenant:admin"}}, refused: true},
		{name: "should_use_only_the_first_value_of_a_duplicate_field", form: url.Values{"access_config": {"read", "write"}},
			want: []string{managementtoken.ScopeConfigRead}},
		{name: "should_give_nothing_for_an_unknown_row_field", form: url.Values{"access_nothing": {"write"}}, want: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := scopesFromAccessForm(tc.form, rows, risky)

			if tc.refused {
				assert.Error(t, err)
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestFillAccess_should_select_read_in_each_row_by_default(t *testing.T) {
	rows, risky := accessOptions(managementtoken.ScopeNames(), nil)

	fillAccess(url.Values{}, rows, risky)

	assert.Equal(t, map[string]string{"config": "read", "leaderboards": "read", "keys": "read", "matchmaking": "read", "players": "read", "limits": "read", "fleets": "read", "fleet_connections": "read"}, selections(rows))
}

func TestFillAccess_should_step_down_from_a_disabled_option(t *testing.T) {
	rows, risky := accessOptions([]string{managementtoken.ScopeConfigRead}, nil)

	fillAccess(url.Values{"fill": {"read_write"}}, rows, risky)

	assert.Equal(t, map[string]string{"config": "read", "leaderboards": "none", "keys": "none", "matchmaking": "none", "players": "none", "limits": "none", "fleets": "none", "fleet_connections": "none"}, selections(rows))
}

func TestFillAccess_read_write_should_write_where_possible(t *testing.T) {
	rows, risky := accessOptions(managementtoken.ScopeNames(), nil)

	fillAccess(url.Values{"fill": {"read_write"}}, rows, risky)

	assert.Equal(t, map[string]string{"config": "write", "leaderboards": "write", "keys": "write", "matchmaking": "read", "players": "read", "limits": "write", "fleets": "write", "fleet_connections": "read"}, selections(rows))
}

// riskyScopes returns every class 2 scope of the table.
func riskyScopes() []string {
	var out []string
	for _, s := range managementtoken.Scopes {
		if s.Class == managementtoken.ClassRisky {
			out = append(out, s.Scope)
		}
	}
	return out
}

func checkedBoxes(risky []RiskyBoxView) []string {
	out := []string{}
	for _, b := range risky {
		if b.Checked {
			out = append(out, b.Scope)
		}
	}
	return out
}

func TestFillAccess_quick_fill_should_never_check_a_risky_box(t *testing.T) {
	for _, fill := range []string{fillReadOnly, fillReadWrite} {
		t.Run(fill, func(t *testing.T) {
			rows, risky := accessOptions(managementtoken.ScopeNames(), nil)

			fillAccess(url.Values{"fill": {fill}, "risky": riskyScopes()}, rows, risky)

			assert.Empty(t, checkedBoxes(risky))
		})
	}
}

func TestFillAccess_default_form_should_check_no_risky_box(t *testing.T) {
	rows, risky := accessOptions(managementtoken.ScopeNames(), nil)

	fillAccess(url.Values{}, rows, risky)

	assert.Empty(t, checkedBoxes(risky))
}

func TestAccessRows_read_and_write_should_give_no_risky_scope(t *testing.T) {
	var got []string
	for _, res := range managementtoken.Resources {
		got = append(got, res.WriteScopes()...)
	}

	for _, scope := range riskyScopes() {
		assert.NotContains(t, got, scope)
	}
}

func TestAccessOptions_should_build_the_risky_boxes_from_the_scope_table(t *testing.T) {
	needs := map[string]string{
		managementtoken.ScopeKeysRevoke:           "Needs read access to API keys",
		managementtoken.ScopeKeysSecret:           "",
		managementtoken.ScopeSteamWrite:           "",
		managementtoken.ScopePlayersPII:           "Needs read access to Players",
		managementtoken.ScopePlayersInvite:        "Needs read access to Players and access to player email and display name",
		managementtoken.ScopeAllocationsWrite:     "Needs read access to Fleets",
		managementtoken.ScopeFleetConnectionsTest: "",
	}
	_, risky := accessOptions(managementtoken.ScopeNames(), nil)
	for scope, need := range needs {
		t.Run(scope, func(t *testing.T) {
			s, _ := managementtoken.Scope(scope)

			assert.Equal(t, RiskyBoxView{Scope: scope, Label: s.Label, Needs: need}, riskyBox(t, risky, scope))
		})
	}
}

func TestTokenAccessValues_should_round_trip_through_the_form(t *testing.T) {
	scopes := []string{managementtoken.ScopeConfigRead, managementtoken.ScopeConfigWrite, managementtoken.ScopeOriginsWrite,
		managementtoken.ScopeMatchmakingRead, managementtoken.ScopeKeysRead, managementtoken.ScopeKeysCreate, managementtoken.ScopeKeysWrite,
		managementtoken.ScopePlayersRead, managementtoken.ScopePlayersPII, managementtoken.ScopeKeysRevoke, managementtoken.ScopeKeysSecret}
	rows, risky := accessOptions(managementtoken.ScopeNames(), nil)

	got, _ := scopesFromAccessForm(tokenAccessValues(scopes), rows, risky)

	assert.ElementsMatch(t, scopes, got)
}

// "New token like this" for a token with no risky scope checks no risky
// box: a risky box comes only from a token that has it.
func TestTokenAccessValues_should_give_no_risky_value_for_a_token_without_risky_scopes(t *testing.T) {
	var normal []string
	for _, s := range managementtoken.Scopes {
		if s.Class == managementtoken.ClassNormal {
			normal = append(normal, s.Scope)
		}
	}

	got := tokenAccessValues(normal)

	assert.Empty(t, got["risky"])
}

func TestAccessWords(t *testing.T) {
	cases := []struct {
		name   string
		scopes []string
		want   string
	}{
		{name: "should_say_no_access_for_no_scopes", scopes: nil, want: "No access"},
		{name: "should_name_each_row", scopes: []string{
			managementtoken.ScopeConfigRead, managementtoken.ScopeConfigWrite, managementtoken.ScopeOriginsWrite,
			managementtoken.ScopeLeaderboardsRead,
		}, want: "Remote config and origins: read and write · Leaderboards: read"},
		{name: "should_name_the_extra_scopes_of_a_partial_row", scopes: []string{
			managementtoken.ScopeConfigRead, managementtoken.ScopeConfigWrite,
		}, want: "Remote config and origins: read, config:write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := accessWords(tc.scopes)

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAccessWords_should_report_risky_access(t *testing.T) {
	scope := managementtoken.ScopePlayersPII

	words, risky := accessWords([]string{scope})

	assert.Equal(t, []any{"Risky: " + scope, true}, []any{words, risky})
}

func TestRequestScopeText_should_name_the_scope_and_the_scope_it_needs(t *testing.T) {
	got := requestScopeText([]string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersInvite})

	assert.Equal(t, "players:invite inactive: the token does not have players:pii", got)
}

func TestRequestScopeText_should_be_empty_when_each_request_scope_is_there(t *testing.T) {
	got := requestScopeText([]string{managementtoken.ScopePlayersRead, managementtoken.ScopePlayersPII, managementtoken.ScopePlayersInvite})

	assert.Empty(t, got)
}

func TestFeatureGate(t *testing.T) {
	auth, err := rbac.NewMemoryAuthorizer()
	require.NoError(t, err)
	cases := []struct {
		name     string
		switchOn bool
		feature  rbac.Feature
		want     string
	}{
		{name: "should_pass_a_row_without_feature", feature: "", want: ""},
		{name: "should_say_turned_off_when_the_switch_is_off", switchOn: false, feature: rbac.FeatureDedicatedServers, want: reasonSwitch},
		{name: "should_say_not_enabled_when_the_grant_is_missing", switchOn: true, feature: rbac.FeatureDedicatedServers, want: reasonGrant},
		{name: "should_not_say_turned_off_for_a_feature_without_a_server_switch", switchOn: false, feature: rbac.FeatureMatchmaker, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{cfg: Config{FleetEnabled: tc.switchOn}, rbac: auth}

			got, err := h.featureGate(context.Background(), 1, 2, tc.feature)
			require.NoError(t, err)

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestTokenAccessValues_should_map_keys_without_keys_write_to_read(t *testing.T) {
	got := tokenAccessValues([]string{managementtoken.ScopeKeysRead, managementtoken.ScopeKeysCreate})

	assert.Equal(t, "read", got.Get("access_keys"))
}

func TestAccessOptions_should_give_each_reason_on_the_fleets_row(t *testing.T) {
	cases := []struct {
		name      string
		grantable []string
		gate      string
		want      string
	}{
		{name: "should_say_turned_off_when_the_switch_is_off", gate: reasonSwitch, want: reasonSwitch},
		{name: "should_say_not_enabled_when_the_grant_is_missing", gate: reasonGrant, want: reasonGrant},
		{name: "should_say_role_when_the_creator_fails_the_pair", want: reasonRole},
		{name: "should_give_no_reason_when_the_creator_passes_the_pair", grantable: []string{managementtoken.ScopeFleetRead, managementtoken.ScopeFleetWrite}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, _ := accessOptions(tc.grantable, map[string]string{"fleets": tc.gate})

			var got string
			for _, r := range rows {
				if r.Name == "fleets" {
					got = r.Reason
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// The test box follows the gate of the fleet connections row: the switch
// and both grants.
func TestAccessOptions_should_give_the_gate_of_the_fleet_connections_row_to_the_test_box(t *testing.T) {
	for _, gate := range []string{reasonSwitch, reasonGrant} {
		t.Run(gate, func(t *testing.T) {
			_, risky := accessOptions(managementtoken.ScopeNames(), map[string]string{"fleet_connections": gate})

			assert.Equal(t, gate, riskyBox(t, risky, managementtoken.ScopeFleetConnectionsTest).Reason)
		})
	}
}

func TestScopesFromAccessForm_should_give_the_test_without_the_read(t *testing.T) {
	rows, risky := accessOptions(managementtoken.ScopeNames(), nil)

	got, err := scopesFromAccessForm(url.Values{"access_fleet_connections": {"none"}, "risky": {managementtoken.ScopeFleetConnectionsTest}}, rows, risky)
	require.NoError(t, err)

	assert.Equal(t, []string{managementtoken.ScopeFleetConnectionsTest}, got)
}

func TestValidManagementTokenLabel(t *testing.T) {
	cases := []struct {
		name  string
		label string
		want  bool
	}{
		{"should_accept_plain_text", "ci build", true},
		{"should_refuse_a_right_to_left_override", "abc\u202edef", false},
		{"should_refuse_a_left_to_right_mark", "abc\u200edef", false},
		{"should_refuse_an_isolate", "abc\u2066def", false},
		{"should_refuse_a_control_character", "abc\tdef", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, validManagementTokenLabel(tc.label))
		})
	}
}
