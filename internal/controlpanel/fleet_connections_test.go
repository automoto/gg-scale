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
	writeText := func(err error) string {
		text, _, _ := fleet.ConnectionWriteText(err)
		return text
	}
	failed := func(ce *fleet.ConnectionError) string { return textConnectionTestFail + " " + ce.Error() }
	cases := []struct {
		name   string
		err    error
		called bool
		status int
		text   string
	}{
		{"in use", wrapped(fleet.ErrConnectionInUse), false, http.StatusConflict, writeText(fleet.ErrConnectionInUse)},
		{"has fleets", wrapped(fleet.ErrConnectionHasFleets), false, http.StatusConflict, writeText(fleet.ErrConnectionHasFleets)},
		{"limit", wrapped(fleet.ErrConnectionLimit), false, http.StatusConflict, writeText(fleet.ErrConnectionLimit)},
		{"stale", wrapped(fleet.ErrConnectionStale), false, http.StatusConflict, writeText(fleet.ErrConnectionStale)},
		{"changed", wrapped(fleet.ErrConnectionChanged), false, http.StatusConflict, writeText(fleet.ErrConnectionChanged)},
		{"busy", fleet.ErrConnectionBusy, false, http.StatusServiceUnavailable, writeText(fleet.ErrConnectionBusy)},
		{"test limit", fleet.ErrConnectionTestLimit, false, http.StatusTooManyRequests, writeText(fleet.ErrConnectionTestLimit)},
		{"grant", wrapped(fleet.ErrFeatureRevoked), false, http.StatusForbidden, "This fleet backend is not enabled for this Account Tenant."},
		{"not found", wrapped(fleet.ErrConnectionNotFound), false, http.StatusNotFound, "Not Found"},
		{"project", fleet.ErrProjectNotFound, false, http.StatusNotFound, "Not Found"},
		{"plugin", fleet.ErrPluginNotAllowed, false, http.StatusServiceUnavailable, "the fleet backend is not available"},
		{"plugin not in the list", errPluginChoice, false, http.StatusUnprocessableEntity, textPluginChoice},
		{"sealed", wrapped(fleet.ErrCredentialsNotOpened), false, http.StatusServiceUnavailable, "the fleet backend is not available"},
		{"field", fleet.ErrConnectionNameInvalid, false, http.StatusUnprocessableEntity, fleet.ErrConnectionNameInvalid.Error()},
		{"taken name", wrapped(fleet.ErrConnectionNameTaken), false, http.StatusUnprocessableEntity, fleet.ErrConnectionNameTaken.Error()},
		{"address before the call", fleet.ErrConnectionAddressRefused, false, http.StatusUnprocessableEntity, fleet.ErrConnectionAddressRefused.Error()},
		{"missing secret before the call", fleet.ErrConnectionSecretMissing, false, http.StatusUnprocessableEntity, fleet.ErrConnectionSecretMissing.Error()},
		{"no live plugin before the call", fleet.ErrConnectionPlugin, false, http.StatusServiceUnavailable, "the fleet backend is not available"},
		{"class", fleet.ErrConnectionTLS, true, http.StatusUnprocessableEntity, failed(fleet.ErrConnectionTLS)},
		{"timeout", context.DeadlineExceeded, true, http.StatusUnprocessableEntity, failed(fleet.ErrConnectionTimeout)},
		{"grant from the plugin", fleet.ErrFeatureRevoked, true, http.StatusUnprocessableEntity, failed(fleet.ErrConnectionPlugin)},
		{"not found from the plugin", fleet.ErrNotFound, true, http.StatusUnprocessableEntity, failed(fleet.ErrConnectionPlugin)},
		{"sealed at the plugin", fleet.ErrCredentialsNotOpened, true, http.StatusUnprocessableEntity, failed(fleet.ErrConnectionCredentials)},
		{"other", errors.New("pq: secret-ish detail"), false, http.StatusInternalServerError, textConnectionFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, status := connectionError(fleet.TestResult{}, tc.err, tc.called, false)

			assert.Equal(t, []any{tc.status, tc.text}, []any{status, text})
		})
	}
}

// A write that the store refuses after a test that passed keeps the text of
// the write.
func TestConnectionError_should_keep_the_write_error_after_a_passed_test(t *testing.T) {
	passed := fleet.TestResult{Reachable: true, CredentialsOK: true}
	want, _, _ := fleet.ConnectionWriteText(fleet.ErrConnectionStale)

	text, status := connectionError(passed, fmt.Errorf("fleet: update connection: %w", fleet.ErrConnectionStale), true, true)

	assert.Equal(t, []any{http.StatusConflict, want}, []any{status, text})
}

func TestConnectionError_should_name_the_first_check_of_a_test_that_did_not_pass(t *testing.T) {
	notSaved, _, _ := fleet.ConnectionWriteText(fleet.ErrConnectionTestFailed)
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
			text, status := connectionError(tc.res, fleet.ErrConnectionTestFailed, true, true)

			assert.Equal(t, []any{http.StatusUnprocessableEntity, notSaved + " " + tc.want.Error()}, []any{status, text})
		})
	}
}

func TestPlaceFieldError_should_put_the_text_next_to_the_input_it_names(t *testing.T) {
	cases := map[string]struct {
		err       error
		nameError string
		secretErr string
		placed    bool
	}{
		"taken name":   {fleet.ErrConnectionNameTaken, fleet.ErrConnectionNameTaken.Error(), "", true},
		"secret field": {fleet.ConnectionFieldError("Field token: too long."), "", "Field token: too long.", true},
		"no field":     {fleet.ConnectionFieldError("A field key is not valid."), "", "", false},
		"other error":  {fleet.ErrConnectionBusy, "", "", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			view := ConnectionFormView{Fields: []ConnectionFieldView{{Key: "tok", Type: "secret"}, {Key: "token", Type: "secret"}}}

			placed := placeFieldError(&view, tc.err)

			assert.Equal(t, []any{tc.placed, tc.nameError, "", tc.secretErr}, []any{placed, view.NameError, view.Fields[0].Error, view.Fields[1].Error})
		})
	}
}

func TestConnectionHealth_should_show_the_fixed_text_of_the_class(t *testing.T) {
	cases := map[string]string{
		"":            "Not checked yet.",
		"ok":          fleet.ConnectionClassText("ok"),
		"unreachable": fleet.ErrConnectionUnreachable.Error(),
		"tls":         fleet.ErrConnectionTLS.Error(),
		"unknown":     fleet.ErrConnectionPlugin.Error(),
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
