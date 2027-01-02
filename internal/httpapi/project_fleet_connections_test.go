package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/rbac"
)

var fleetConnectionRoutes = []string{
	"GET /v1/project/fleet-connections",
	"GET /v1/project/fleet-connections/{connection_id}/health",
	"POST /v1/project/fleet-connections/{connection_id}/test",
}

// bodyProperties returns the top-level property names of the JSON request
// body of op.
func bodyProperties(doc *huma.OpenAPI, op *huma.Operation) []string {
	if op.RequestBody == nil || op.RequestBody.Content["application/json"] == nil {
		return nil
	}
	body := op.RequestBody.Content["application/json"].Schema
	if body != nil && body.Ref != "" {
		body = doc.Components.Schemas.SchemaFromRef(body.Ref)
	}
	if body == nil {
		return nil
	}
	var out []string
	for name := range body.Properties {
		out = append(out, name)
	}
	return out
}

// Only the three read and test routes take the scope or name a connection:
// no operation writes a connection or the connection of a fleet.
func TestFleetConnectionScope_should_have_no_write_route(t *testing.T) {
	doc := OpenAPIDoc("1.0.0")
	var got []string
	for path, item := range doc.Paths {
		for method, op := range map[string]*huma.Operation{
			http.MethodGet: item.Get, http.MethodPut: item.Put, http.MethodPost: item.Post,
			http.MethodDelete: item.Delete, http.MethodPatch: item.Patch,
		} {
			if op == nil {
				continue
			}
			scope, _ := op.Metadata[managementScopeMetadata].(string)
			anyScope, _ := op.Metadata[managementAnyScopeMetadata].([]string)
			connScopes := []string{managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetConnectionsTest}
			touches := slices.Contains(connScopes, scope) ||
				slices.ContainsFunc(anyScope, func(s string) bool { return slices.Contains(connScopes, s) }) ||
				strings.Contains(path, "connection") ||
				slices.ContainsFunc(bodyProperties(doc, op), func(p string) bool { return strings.Contains(p, "connection") })
			if touches {
				got = append(got, method+" "+path)
			}
		}
	}
	slices.Sort(got)

	assert.Equal(t, fleetConnectionRoutes, got)
}

// The test sends the stored credentials to the backend, so the read scope
// does not give it.
func TestFleetConnectionOps_should_need_their_scope_both_grants_and_no_tool(t *testing.T) {
	var got []string
	for _, row := range projectOps {
		if !row.connections {
			continue
		}
		got = append(got, fmt.Sprint(row.op.Method+" "+row.op.Path, row.scope, row.fleet, row.noTool, row.pair == nil, len(row.anyScope)))
	}

	scopes := []string{managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetConnectionsTest}
	var want []string
	for i, route := range fleetConnectionRoutes {
		want = append(want, fmt.Sprint(route, scopes[i], true, true, true, 0))
	}
	assert.Equal(t, want, got)
}

// mcp.WithTool adds its own key to the metadata of an operation, so a row
// that is a tool has one key more than the management keys.
func TestProjectOps_operation_should_mark_only_the_tool_rows_as_mcp_tools(t *testing.T) {
	management := []string{managementToolMetadata, managementScopeMetadata, managementAnyScopeMetadata, managementNoToolMetadata}
	var wrong []string
	for _, row := range projectOps {
		extra := 0
		for key := range row.operation().Metadata {
			if !slices.Contains(management, key) {
				extra++
			}
		}
		if (extra == 0) != row.noTool {
			wrong = append(wrong, row.tool)
		}
	}

	assert.Empty(t, wrong)
}

// connectionProbe serves a fleet connection row of rowScope with the two
// grants and the role of the creator.
func connectionProbe(t *testing.T, rowScope string, dedicated, connections bool, role string, scopes ...string) int {
	t.Helper()
	a, err := rbac.NewMemoryAuthorizer()
	require.NoError(t, err)
	if role == rbac.RoleFleetOperator {
		require.NoError(t, a.SetControlPanelMembershipRole(7, 1, "member"))
		require.NoError(t, a.AddControlPanelRole(7, 1, role))
	} else {
		require.NoError(t, a.SetControlPanelMembershipRole(7, 1, role))
	}
	a.OverrideFeatureForTest(rbac.FeatureDedicatedServers, dedicated)
	a.OverrideFeatureForTest(rbac.FeatureFleetConnections, connections)
	row := probeRow(rowScope, nil, "", nil)
	row.fleet, row.connections, row.noTool = true, true, true

	return serveProbeWith(t, row, a, creatorToken(scopes...)).Code
}

func TestProjectHandler_connection_test_row_should_need_the_test_scope_and_the_manage_pair(t *testing.T) {
	read, test := managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetConnectionsTest
	cases := map[string]struct {
		role   string
		scopes []string
		want   int
	}{
		"should_refuse_a_token_with_only_the_read_scope":      {"owner", []string{read}, http.StatusForbidden},
		"should_permit_a_token_with_only_the_test_scope":      {"owner", []string{test}, http.StatusOK},
		"should_permit_a_token_with_both_scopes":              {"owner", []string{read, test}, http.StatusOK},
		"should_refuse_a_fleet_operator_creator":              {rbac.RoleFleetOperator, []string{read, test}, http.StatusForbidden},
		"should_refuse_a_creator_without_the_connection_pair": {"admin", []string{test}, http.StatusForbidden},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := connectionProbe(t, test, true, true, c.role, c.scopes...)

			assert.Equal(t, c.want, got)
		})
	}
}

func TestProjectHandler_connection_row_should_check_the_scope_the_pair_and_both_grants(t *testing.T) {
	scope := managementtoken.ScopeFleetConnectionsRead
	cases := map[string]struct {
		dedicated, connections bool
		role                   string
		scopes                 []string
		want                   int
	}{
		"should_permit_a_token_with_the_scope_and_both_grants": {true, true, "owner", []string{scope}, http.StatusOK},
		"should_refuse_a_token_without_the_scope":              {true, true, "owner", []string{managementtoken.ScopeFleetRead}, http.StatusForbidden},
		"should_refuse_without_the_dedicated_servers_grant":    {false, true, "owner", []string{scope}, http.StatusForbidden},
		"should_refuse_without_the_fleet_connections_grant":    {true, false, "owner", []string{scope}, http.StatusForbidden},
		// A tenant admin has (project, manage) but no fleet connection read.
		"should_refuse_a_creator_without_the_connection_read_pair": {true, true, "admin", []string{scope}, http.StatusForbidden},
		// A member who is also a fleet operator has the connection read pair.
		"should_permit_a_fleet_operator": {true, true, rbac.RoleFleetOperator, []string{scope}, http.StatusOK},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := connectionProbe(t, scope, c.dedicated, c.connections, c.role, c.scopes...)

			assert.Equal(t, c.want, got)
		})
	}
}

func TestFleetConnectionError_should_answer_each_error_with_a_fixed_text(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		text   string
	}{
		{"not_found", fleet.ErrConnectionNotFound, 404, projectNotFoundText},
		{"deleted", fleet.ErrConnectionDeleted, 404, projectNotFoundText},
		{"project_not_found", fleet.ErrProjectNotFound, 404, projectNotFoundText},
		{"feature_revoked", fleet.ErrFeatureRevoked, 403, "Fleet connections are not enabled for this Account Tenant."},
		{"test_failed", fleet.ErrConnectionTestFailed, 422, writeText(fleet.ErrConnectionTestFailed)},
		{"test_limit", fleet.ErrConnectionTestLimit, 429, writeText(fleet.ErrConnectionTestLimit)},
		{"busy", fleet.ErrConnectionBusy, 503, writeText(fleet.ErrConnectionBusy)},
		{"stale", fleet.ErrConnectionStale, 409, writeText(fleet.ErrConnectionStale)},
		{"plugin_not_allowed", fleet.ErrPluginNotAllowed, 503, "the fleet backend is not available"},
		{"plugin_too_old", fleet.ErrPluginTooOld, 503, "the fleet backend is not available"},
		{"credentials_not_opened", fleet.ErrCredentialsNotOpened, 503, "the fleet backend is not available"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := fleetConnectionError(errors.Join(errors.New("marker-203.0.113.9-tok"), tt.err))

			var status huma.StatusError
			require.ErrorAs(t, err, &status)
			assert.Equal(t, []any{tt.status, false, true},
				[]any{status.GetStatus(), strings.Contains(err.Error(), "marker"), strings.Contains(err.Error(), tt.text)})
		})
	}
}

// The errors that a connection test returns for a host refusal (a missing
// secret, no live plugin) reach fleetConnectionError, because no plugin call
// is noted. Each must be a client error with a status, not a raw error that
// huma answers with 500.
func TestFleetConnectionError_should_give_a_status_for_a_host_refusal_of_a_test(t *testing.T) {
	for name, err := range map[string]error{
		"missing secret": fleet.ErrConnectionSecretMissing,
		"no live plugin": fleet.ErrConnectionPlugin,
	} {
		t.Run(name, func(t *testing.T) {
			var se huma.StatusError

			got := fleetConnectionError(err)

			assert.True(t, errors.As(got, &se), "raw error %v becomes a 500", got)
		})
	}
}

func TestFleetConnectionError_should_return_another_error_unchanged(t *testing.T) {
	cause := errors.New("pq: relation x does not exist")

	assert.Equal(t, cause, fleetConnectionError(cause))
}

func writeText(err error) string {
	text, _, _ := fleet.ConnectionWriteText(err)
	return text
}

func TestConnectionTestError_should_answer_422_with_the_class_only(t *testing.T) {
	tests := []struct {
		name string
		res  fleet.TestResult
		err  error
		want string
	}{
		{"unreachable", fleet.TestResult{}, nil, "(unreachable)"},
		{"credentials", fleet.TestResult{Reachable: true}, nil, "(credentials)"},
		{"plugin_error", fleet.TestResult{}, fmt.Errorf("wrap: %w: marker", fleet.ErrConnectionTLS), "(tls)"},
		{"timeout", fleet.TestResult{}, context.DeadlineExceeded, "(timeout)"},
		{"request_name_from_the_plugin", fleet.TestResult{}, errors.New("marker: " + fleet.ErrFeatureRevoked.Error()), "(plugin)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := connectionTestError(tt.res, tt.err)

			var status huma.StatusError
			require.ErrorAs(t, err, &status)
			assert.Equal(t, []any{http.StatusUnprocessableEntity, true, false},
				[]any{status.GetStatus(), strings.Contains(err.Error(), tt.want), strings.Contains(err.Error(), "marker")})
		})
	}
}

func TestConnectionSecrets_should_mark_each_secret_field_set_or_not(t *testing.T) {
	fields := []fleet.ConnectionField{
		{Key: "endpoint", Type: fleet.FieldURL},
		{Key: "token", Type: fleet.FieldSecret},
		{Key: "ca_key", Type: fleet.FieldSecret},
		{Key: "signing", Type: fleet.FieldKeyPair},
	}

	got := connectionSecrets(fields, []string{"old_secret", "token"})

	assert.Equal(t, []projectConnectionSecret{
		{Key: "ca_key", Set: false}, {Key: "old_secret", Set: true}, {Key: "signing", Set: false}, {Key: "token", Set: true},
	}, got)
}

func TestConnectionSecrets_should_list_the_stored_keys_without_a_field_list(t *testing.T) {
	got := connectionSecrets(nil, []string{"token"})

	assert.Equal(t, []projectConnectionSecret{{Key: "token", Set: true}}, got)
}

func TestFleetConnectionAdmin_should_answer_503_without_a_manager_or_an_admin(t *testing.T) {
	var got []int
	for _, d := range []Deps{{}, {Fleet: &fleet.Manager{}}} {
		_, err := fleetConnectionAdmin(d)
		var status huma.StatusError
		require.ErrorAs(t, err, &status)
		got = append(got, status.GetStatus())
	}

	assert.Equal(t, []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable}, got)
}
