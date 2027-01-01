package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// eachFieldType is a valid field list with one field of each type.
func eachFieldType() []fleet.ConnectionField {
	return []fleet.ConnectionField{
		{Key: "namespace", Label: "Namespace", Help: "A DNS label.", Type: fleet.FieldText, Required: true, LockedWhileActive: true, MaxLength: 63},
		{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true},
		{Key: "api_url", Label: "API URL", Type: fleet.FieldURL, Required: true, LockedWhileActive: true},
		{Key: "ca_certificate", Label: "CA certificate", Type: fleet.FieldCertificate},
		{Key: "region", Label: "Region", Type: fleet.FieldChoice, Options: []string{"eu", "us"}},
		{Key: "access_key", Label: "Access key", Type: fleet.FieldKeyPair},
	}
}

func TestValidateFields_should_accept_a_field_of_each_type(t *testing.T) {
	assert.NoError(t, validateFields(eachFieldType()))
}

func TestValidateFields_should_refuse_a_bad_list(t *testing.T) {
	text := func(key string) fleet.ConnectionField {
		return fleet.ConnectionField{Key: key, Label: "Label", Type: fleet.FieldText}
	}
	tooMany := make([]fleet.ConnectionField, 0, 33)
	for i := range 33 {
		tooMany = append(tooMany, text(fmt.Sprintf("f%d", i)))
	}
	manyOptions := make([]string, 65)
	for i := range manyOptions {
		manyOptions[i] = fmt.Sprintf("o%d", i)
	}
	cases := map[string][]fleet.ConnectionField{
		"unknown type":            {{Key: "a", Label: "A", Type: fleet.FieldType(0)}},
		"type after the last":     {{Key: "a", Label: "A", Type: fleet.FieldType(99)}},
		"empty key":               {text("")},
		"key with a capital":      {text("Token")},
		"key with a dash":         {text("api-url")},
		"key that is too long":    {text("a" + strings.Repeat("b", 64))},
		"key with a NUL byte":     {text("a\x00")},
		"duplicate key":           {text("a"), text("a")},
		"empty label":             {{Key: "a", Type: fleet.FieldText}},
		"label that is too long":  {{Key: "a", Label: strings.Repeat("l", 65), Type: fleet.FieldText}},
		"label that is not UTF-8": {{Key: "a", Label: "\xff", Type: fleet.FieldText}},
		"help that is too long":   {{Key: "a", Label: "A", Help: strings.Repeat("h", 257), Type: fleet.FieldText}},
		"choice without options":  {{Key: "a", Label: "A", Type: fleet.FieldChoice}},
		"choice with 65 options":  {{Key: "a", Label: "A", Type: fleet.FieldChoice, Options: manyOptions}},
		"empty option":            {{Key: "a", Label: "A", Type: fleet.FieldChoice, Options: []string{""}}},
		"options on a text field": {{Key: "a", Label: "A", Type: fleet.FieldText, Options: []string{"x"}}},
		"negative max length":     {{Key: "a", Label: "A", Type: fleet.FieldText, MaxLength: -1}},
		"max length too large":    {{Key: "a", Label: "A", Type: fleet.FieldText, MaxLength: 65537}},
		"33 fields":               tooMany,
		"label with a control":    {{Key: "a", Label: "A\x1b[31m", Type: fleet.FieldText}},
		"label with a bidi mark":  {{Key: "a", Label: "A\u202eB", Type: fleet.FieldText}},
		"help with a control":     {{Key: "a", Label: "A", Help: "line\nline", Type: fleet.FieldText}},
		"help with an isolate":    {{Key: "a", Label: "A", Help: "x\u2066y", Type: fleet.FieldText}},
		"option with a control":   {{Key: "a", Label: "A", Type: fleet.FieldChoice, Options: []string{"a\x00"}}},
		"option with a bidi mark": {{Key: "a", Label: "A", Type: fleet.FieldChoice, Options: []string{"\u202aeu"}}},
		"label with a zwsp":       {{Key: "a", Label: "A\u200bB", Type: fleet.FieldText}},
		"help with a joiner":      {{Key: "a", Label: "A", Help: "x\u2060y", Type: fleet.FieldText}},
		"option with a BOM":       {{Key: "a", Label: "A", Type: fleet.FieldChoice, Options: []string{"\ufeffeu"}}},
	}
	for name, fields := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, validateFields(fields))
		})
	}
}

// No backend was asked: the fixed text that a caller sees says that a
// credential is missing, in the credentials class.
func TestErrMissingSecret_should_give_a_true_fixed_text_of_the_credentials_class(t *testing.T) {
	var ce *fleet.ConnectionError
	require.ErrorAs(t, ErrMissingSecret, &ce)

	assert.Equal(t,
		[]any{"A required credential of the connection is missing.", "credentials", true},
		[]any{ce.Error(), ce.Class(), errors.Is(ErrMissingSecret, fleet.ErrConnectionCredentials)})
}

// The plugin side sends the same refusal over the wire, and the host gets
// the same fixed text back.
func TestErrMissingSecret_should_keep_its_text_over_the_wire(t *testing.T) {
	st, _ := status.FromError(connErrToStatus(fleet.ErrConnectionSecretMissing, ErrMissingSecret.Error()))

	got := connErrorFor(st)

	assert.Equal(t, []any{codes.Unauthenticated, fleet.ErrConnectionSecretMissing}, []any{st.Code(), got})
}

// The host shows only the permission names of its own list for the plugin.
// Any other name, of any form, becomes one fixed entry, so the test still
// fails and no text that the plugin chose reaches a tenant.
func TestPermissionNames_should_keep_only_the_names_of_the_host_list(t *testing.T) {
	known := []string{"get gameservers.agones.dev", "delete gameservers.agones.dev"}
	names := []string{"get gameservers.agones.dev", "get pods", "visit evil.example.com/login", "get\x1b[2Jpods", "get gameservers.agones.dev"}

	got := permissionNames(names, known)

	assert.Equal(t, []string{"get gameservers.agones.dev", unknownPermission}, got)
}

func TestPermissionNames_should_keep_a_failed_test_when_the_plugin_has_no_host_list(t *testing.T) {
	got := permissionNames([]string{"get pods"}, nil)

	assert.Equal(t, []string{unknownPermission}, got)
}

// The list is keyed by the name that the plugin itself answers, not by the
// launch name that an operator chose for the binary.
func TestKnownPermissions_should_list_the_five_permissions_of_an_agones_start(t *testing.T) {
	assert.Equal(t, []any{[]string{
		"create gameserverallocations.allocation.agones.dev",
		"get gameservers.agones.dev",
		"list gameservers.agones.dev",
		"watch gameservers.agones.dev",
		"delete gameservers.agones.dev",
	}, []string(nil)}, []any{knownPermissions["plugin:agones"], knownPermissions["agones"]})
}

// A field list is small. A larger GetManifest answer is refused by the
// transport before the host reads it.
func TestGetManifest_should_refuse_an_answer_above_the_receive_limit(t *testing.T) {
	c := dialServer(t, &manifestServer{fields: []*fleetpb.ConnectionField{
		{Key: "a", Label: strings.Repeat("l", 2000000), Type: fleetpb.FieldType_FIELD_TYPE_TEXT},
	}})

	_, err := c.fetchFields(context.Background())

	assert.Equal(t, codes.ResourceExhausted, status.Code(errors.Unwrap(err)), "err: %v", err)
}

func TestGetManifest_should_round_trip_each_field_type(t *testing.T) {
	c, cleanup := dialBufconn(t, &connectionImpl{fields: eachFieldType()})
	defer cleanup()

	got, err := c.fetchFields(context.Background())

	require.NoError(t, err)
	assert.Equal(t, eachFieldType(), got)
}

// manifestServer answers GetManifest with a fixed list, or with err.
type manifestServer struct {
	fleetpb.UnimplementedFleetBackendServer
	fields      []*fleetpb.ConnectionField
	labelSearch bool
	err         error
}

const fieldsMarker = "FIELDSMARKER-https://10.9.8.7/internal"

// A plugin chooses the text of a failed GetManifest and the keys of its
// field list. Neither reaches a caller of a connection call; the launch log
// keeps a short form.
func TestGRPCClient_should_keep_the_text_of_a_refused_field_list_from_each_caller(t *testing.T) {
	longKey := "K" + strings.Repeat("x", 5000) + fieldsMarker
	tests := map[string]*manifestServer{
		"manifest error text": {err: status.Error(codes.Internal, fieldsMarker)},
		"long bad key":        {fields: []*fleetpb.ConnectionField{{Key: longKey, Label: "L", Type: fleetpb.FieldType_FIELD_TYPE_TEXT}}},
	}
	for name, srv := range tests {
		t.Run(name, func(t *testing.T) {
			// Arrange
			var logs strings.Builder
			c := dialServer(t, srv)
			c.logger = slog.New(slog.NewTextHandler(&logs, nil))
			c.fields, c.fieldsErr = loadFields(LaunchConfig{Name: "example"}, c)

			// Act
			_, allocErr := c.Allocate(context.Background(), markerConnection(), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})
			_, fieldsErr := c.ConnectionFields()

			// Assert
			text := allocErr.Error() + fieldsErr.Error()
			assert.NotContains(t, text, fieldsMarker, "the plugin text reached a caller")
			assert.ErrorIs(t, allocErr, fleet.ErrPluginNotAllowed)
			assert.ErrorIs(t, fieldsErr, fleet.ErrPluginNotAllowed)
			assert.Less(t, logs.Len(), 1024, "the launch log keeps a short form")
		})
	}
}

func (s *manifestServer) GetManifest(context.Context, *fleetpb.GetManifestRequest) (*fleetpb.GetManifestResponse, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &fleetpb.GetManifestResponse{Fields: s.fields, LabelSearch: s.labelSearch}, nil
}

// noLabelSearchImpl serves connections but cannot end a server by its
// label: it has no CleanupResolution.
type noLabelSearchImpl struct {
	fakeBackend
}

func (b *noLabelSearchImpl) Fields() []fleet.ConnectionField {
	return []fleet.ConnectionField{{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true}}
}

func (b *noLabelSearchImpl) TestConnection(context.Context, *fleet.Connection) (fleet.TestResult, error) {
	return fleet.TestResult{}, nil
}

func (b *noLabelSearchImpl) ForgetConnection(context.Context, int64) error { return nil }

// A project plugin must find a server by its label: the host ends a server
// whose start did not write its reference that way. A plugin that cannot is
// refused as a project plugin at launch.
func TestGetManifest_should_refuse_a_plugin_that_cannot_find_a_server_by_its_label(t *testing.T) {
	cases := map[string]func(t *testing.T) *grpcClient{
		"answer with no label search": func(t *testing.T) *grpcClient {
			return dialServer(t, &manifestServer{fields: []*fleetpb.ConnectionField{
				{Key: "token", Label: "Token", Type: fleetpb.FieldType_FIELD_TYPE_SECRET, Required: true},
			}})
		},
		"backend with no label cleanup": func(t *testing.T) *grpcClient {
			c, cleanup := dialBufconn(t, &noLabelSearchImpl{})
			t.Cleanup(cleanup)
			return c
		},
	}
	for name, dial := range cases {
		t.Run(name, func(t *testing.T) {
			c := dial(t)

			_, err := c.fetchFields(context.Background())

			assert.ErrorIs(t, err, ErrNoLabelSearch)
		})
	}
}

func TestGetManifest_should_refuse_a_field_type_that_the_host_does_not_know(t *testing.T) {
	c := dialServer(t, &manifestServer{fields: []*fleetpb.ConnectionField{
		{Key: "token", Label: "Token", Type: fleetpb.FieldType(99)},
	}})

	_, err := c.fetchFields(context.Background())

	assert.ErrorContains(t, err, "token")
}

func TestGetManifest_of_a_backend_without_connections_should_report_no_fields(t *testing.T) {
	c, cleanup := dialBufconn(t, &fakeBackend{})
	defer cleanup()

	_, err := c.fetchFields(context.Background())

	assert.ErrorIs(t, err, ErrNoConnectionFields)
}

func TestGetManifest_at_version_1_should_not_ask_the_plugin(t *testing.T) {
	fake := &countingClient{}
	c := newGRPCClient(context.Background(), fake, 1)

	_, err := c.fetchFields(context.Background())

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrPluginTooOld), fake.sent})
}

func TestGRPCClient_with_a_refused_field_list_should_refuse_a_connection_before_any_request(t *testing.T) {
	fake := &countingClient{}
	c := newGRPCClient(context.Background(), fake, 2)
	c.fieldsErr = ErrNoConnectionFields

	_, err := c.Allocate(context.Background(), markerConnection(), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, ErrCannotServeConnections), fake.sent})
}

func TestGRPCClient_with_a_refused_field_list_should_serve_the_platform_default(t *testing.T) {
	fake := &countingClient{}
	c := newGRPCClient(context.Background(), fake, 2)
	c.fieldsErr = ErrNoConnectionFields

	_, err := c.Allocate(context.Background(), nil, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.NoError(t, err)
}

func TestTestConnection_should_round_trip_the_result(t *testing.T) {
	want := fleet.TestResult{Reachable: true, CredentialsOK: true, MissingPermissions: []string{"create gameserverallocations.allocation.agones.dev"}}
	impl := &connectionImpl{result: want}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()
	c.permissions = knownPermissions["plugin:agones"]

	got, err := c.TestConnection(context.Background(), markerConnection())

	require.NoError(t, err)
	assert.Equal(t, []any{want, versionMarker}, []any{got, impl.got[0].Secrets["token"]})
}

func TestTestConnection_should_keep_only_permission_names_of_the_host_list(t *testing.T) {
	names := []string{
		"delete gameservers.agones.dev",
		"has " + versionMarker,
		"bad\nline",
		"<script>",
		strings.Repeat("p", 129),
		"",
	}
	impl := &connectionImpl{result: fleet.TestResult{Reachable: true, MissingPermissions: names}}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()
	c.permissions = knownPermissions["plugin:agones"]

	got, err := c.TestConnection(context.Background(), markerConnection())

	require.NoError(t, err)
	assert.Equal(t, []string{"delete gameservers.agones.dev", unknownPermission}, got.MissingPermissions)
}

func TestTestConnection_should_show_many_unknown_names_as_one_entry(t *testing.T) {
	names := make([]string, 40)
	for i := range names {
		names[i] = fmt.Sprintf("get thing%d", i)
	}
	c, cleanup := dialBufconn(t, &connectionImpl{result: fleet.TestResult{MissingPermissions: names}})
	defer cleanup()
	c.permissions = knownPermissions["plugin:agones"]

	got, err := c.TestConnection(context.Background(), markerConnection())

	require.NoError(t, err)
	assert.Equal(t, []string{unknownPermission}, got.MissingPermissions)
}

func TestForgetConnection_should_reach_the_plugin(t *testing.T) {
	impl := &connectionImpl{}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	err := c.ForgetConnection(context.Background(), 9)

	require.NoError(t, err)
	assert.Equal(t, []int64{9}, impl.forgot)
}

func TestForgetConnection_at_version_1_should_not_ask_the_plugin(t *testing.T) {
	fake := &countingClient{}
	c := newGRPCClient(context.Background(), fake, 1)

	err := c.ForgetConnection(context.Background(), 9)

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrPluginTooOld), fake.sent})
}

func TestPlugin_connection_call_to_a_backend_without_connections_should_be_unsupported(t *testing.T) {
	c, cleanup := dialBufconn(t, &fakeBackend{})
	defer cleanup()

	err := c.ForgetConnection(context.Background(), 9)

	assert.ErrorIs(t, err, fleet.ErrUnsupported)
}
