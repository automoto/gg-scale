package controlpanel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

func TestConnectionFieldsFragment_should_render_a_secret_input_with_no_value(t *testing.T) {
	html := renderToString(t, ConnectionFieldsFragment([]ConnectionFieldView{
		{Key: "token", Label: "Token", Type: "secret", SecretSet: true, Value: "tok-LEAK"},
	}))

	assert.Equal(t,
		[]bool{true, false, true},
		[]bool{contains(html, `type="password" name="secret_token" autocomplete="new-password"`), contains(html, "tok-LEAK"), contains(html, ">set</span>")})
}

func TestConnectionFieldsFragment_should_say_not_set_for_a_secret_with_no_value(t *testing.T) {
	html := renderToString(t, ConnectionFieldsFragment([]ConnectionFieldView{{Key: "token", Label: "Token", Type: "secret"}}))

	assert.Contains(t, html, ">not set</span>")
}

func TestConnectionFieldsFragment_should_offer_the_remove_box_of_an_optional_secret_that_is_set(t *testing.T) {
	html := renderToString(t, ConnectionFieldsFragment([]ConnectionFieldView{{Key: "extra", Label: "Extra", Type: "secret", SecretSet: true, CanClear: true}}))

	assert.Contains(t, html, `name="clear_secret" value="extra"`)
}

func TestConnectionFieldsFragment_should_render_a_key_pair_with_a_plain_key_id_and_an_empty_secret(t *testing.T) {
	html := renderToString(t, ConnectionFieldsFragment([]ConnectionFieldView{{Key: "key", Label: "Key", Type: "key_pair", Value: "AKID", SecretSet: true}}))

	assert.Equal(t,
		[]bool{true, true},
		[]bool{contains(html, `name="setting_key" value="AKID"`), contains(html, `type="password" name="secret_key" autocomplete="new-password"`)})
}

func TestConnectionFieldViews_should_never_copy_a_secret_value(t *testing.T) {
	fields := []fleet.ConnectionField{{Key: "token", Type: fleet.FieldSecret, Required: true}, {Key: "extra", Type: fleet.FieldSecret}}

	views := connectionFieldViews(fields, map[string]string{"token": "tok-LEAK", "extra": "tok-LEAK2"}, []string{"token", "extra"}, nil)

	assert.Equal(t,
		[]ConnectionFieldView{
			{Key: "token", Type: "secret", Required: true, SecretSet: true},
			{Key: "extra", Type: "secret", SecretSet: true, CanClear: true},
		}, views)
}

func TestConnectionFormValues_should_read_only_the_fields_of_the_plugin(t *testing.T) {
	fields := []fleet.ConnectionField{{Key: "api_url", Type: fleet.FieldURL}, {Key: "token", Type: fleet.FieldSecret}}

	settings, secrets := connectionFormValues(fields, map[string][]string{
		"setting_api_url": {" https://203.0.113.10 "}, "secret_token": {"tok-1"}, "setting_token": {"plain"}, "setting_kubeconfig": {"x"},
	})

	assert.Equal(t,
		[]any{map[string]string{"api_url": "https://203.0.113.10"}, fleet.Secrets{"token": "tok-1"}},
		[]any{settings, secrets})
}

func TestConnectionError_should_give_each_error_its_status_and_fixed_text(t *testing.T) {
	wrapped := func(err error) error { return fmt.Errorf("fleet: update connection: %w: secret-ish detail", err) }
	cases := []struct {
		name   string
		err    error
		status int
		text   string
	}{
		{"in use", wrapped(fleet.ErrConnectionInUse), http.StatusConflict, fleet.ErrConnectionInUse.Error()},
		{"has fleets", wrapped(fleet.ErrConnectionHasFleets), http.StatusConflict, fleet.ErrConnectionHasFleets.Error()},
		{"limit", wrapped(fleet.ErrConnectionLimit), http.StatusConflict, fleet.ErrConnectionLimit.Error()},
		{"stale", wrapped(fleet.ErrConnectionChanged), http.StatusConflict, textConnectionStale},
		{"busy", fleet.ErrConnectionBusy, http.StatusConflict, fleet.ErrConnectionBusy.Error()},
		{"test limit", fleet.ErrConnectionTestLimit, http.StatusTooManyRequests, fleet.ErrConnectionTestLimit.Error()},
		{"grant", wrapped(fleet.ErrFeatureRevoked), http.StatusForbidden, "This fleet backend is not enabled for this Account Tenant."},
		{"not found", wrapped(fleet.ErrConnectionNotFound), http.StatusNotFound, "Not Found"},
		{"project", fleet.ErrProjectNotFound, http.StatusNotFound, "Not Found"},
		{"plugin", fleet.ErrPluginNotAllowed, http.StatusServiceUnavailable, "the fleet backend is not available"},
		{"plugin not in the list", errPluginChoice, http.StatusUnprocessableEntity, textPluginChoice},
		{"sealed", wrapped(fleet.ErrCredentialsNotOpened), http.StatusServiceUnavailable, "the fleet backend is not available"},
		{"field", fleet.ErrConnectionNameInvalid, http.StatusUnprocessableEntity, fleet.ErrConnectionNameInvalid.Error()},
		{"class", fleet.ErrConnectionTLS, http.StatusUnprocessableEntity, textConnectionTestFail + " " + fleet.ErrConnectionTLS.Error()},
		{"timeout", context.DeadlineExceeded, http.StatusUnprocessableEntity, textConnectionTestFail + " " + fleet.ErrConnectionTimeout.Error()},
		{"other", errors.New("pq: secret-ish detail"), http.StatusInternalServerError, textConnectionFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, status := connectionError(fleet.TestResult{}, tc.err, false)

			assert.Equal(t, []any{tc.status, tc.text}, []any{status, text})
		})
	}
}

func TestConnectionError_should_name_the_first_check_of_a_test_that_did_not_pass(t *testing.T) {
	cases := []struct {
		name string
		res  fleet.TestResult
		want *fleet.ConnectionError
	}{
		{"unreachable", fleet.TestResult{}, fleet.ErrConnectionUnreachable},
		{"credentials", fleet.TestResult{Reachable: true}, fleet.ErrConnectionCredentials},
		{"permissions", fleet.TestResult{Reachable: true, CredentialsOK: true, MissingPermissions: []string{"plugin text"}}, fleet.ErrConnectionPermissions},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, status := connectionError(tc.res, fleet.ErrConnectionTestFailed, true)

			assert.Equal(t, []any{http.StatusUnprocessableEntity, textConnectionNotSaved + " " + tc.want.Error()}, []any{status, text})
		})
	}
}

func TestConnectionHealth_should_show_the_fixed_text_of_the_class(t *testing.T) {
	cases := map[string]string{
		"":            "Not checked yet.",
		"ok":          "The last check passed.",
		"unreachable": fleet.ErrConnectionUnreachable.Error(),
		"tls":         fleet.ErrConnectionTLS.Error(),
		"unknown":     "The last check did not pass.",
	}
	for class, want := range cases {
		assert.Equal(t, want, connectionHealth(class, nil).Text, class)
	}
}

func TestConnectionsListPage_should_show_the_locked_section_with_a_request_button(t *testing.T) {
	html := renderToString(t, ConnectionsListPage(ConnectionsListView{
		ConnectionsBase: ConnectionsBase{TenantID: 1, ProjectID: 2, CSRFToken: "csrf"},
		Locked:          true,
		Request:         []FeatureOptionView{{Value: "fleet_connections", Label: "Fleet backend connections of each Game Project"}},
	}))

	assert.Equal(t,
		[]bool{true, true, true, false},
		[]bool{
			contains(html, "Backend connections are locked"),
			contains(html, `action="/v1/control-panel/tenants/1/settings/change-requests"`),
			contains(html, `name="feature" value="fleet_connections"`),
			contains(html, "New connection"),
		})
}

func TestParseConnectionChoice_should_accept_only_a_connection_of_the_project_and_the_backend(t *testing.T) {
	conns := []*fleet.Connection{{ID: 4, Plugin: "agones"}, {ID: 5, Plugin: "other"}}
	cases := []struct {
		name    string
		value   string
		want    *int64
		wantErr bool
	}{
		{"platform default", "", nil, false},
		{"connection of the backend", "4", ptr(int64(4)), false},
		{"connection of another plugin", "5", nil, true},
		{"connection of another project", "6", nil, true},
		{"not a number", "4x", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, errText := parseConnectionChoice(tc.value, conns, "plugin:agones")

			assert.Equal(t, []any{tc.want, tc.wantErr}, []any{got, errText != ""})
		})
	}
}

func TestEditConnectionOptions_should_keep_the_stored_connection_as_a_choice(t *testing.T) {
	opts := editConnectionOptions(EditFleetView{Backend: "plugin:agones", ConnectionID: "9", Connections: []ConnectionOptionView{{ID: 4}}})

	assert.Equal(t, []int64{4, 9}, []int64{opts[0].ID, opts[1].ID})
}

func ptr[T any](v T) *T { return &v }

var contains = strings.Contains
