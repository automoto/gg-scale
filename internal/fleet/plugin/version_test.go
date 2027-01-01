package plugin

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// countingClient records each request that would leave the host. Any method
// it does not override panics, so a call it does not know about also fails
// the test.
type countingClient struct {
	fleetpb.FleetBackendClient
	sent  int
	conns []*fleetpb.Connection
	// echo makes Allocate name the connection of the request, as a plugin
	// that used it. Without it, no answer names a connection.
	echo bool
}

func (c *countingClient) record(conn *fleetpb.Connection) {
	c.sent++
	c.conns = append(c.conns, conn)
}

func (c *countingClient) Allocate(_ context.Context, r *fleetpb.AllocateRequest, _ ...grpc.CallOption) (*fleetpb.AllocateResponse, error) {
	c.record(r.GetConnection())
	resp := &fleetpb.AllocateResponse{Allocation: &fleetpb.Allocation{Status: fleetpb.AllocationStatus_ALLOCATION_STATUS_READY}}
	if c.echo && r.GetConnection() != nil {
		resp.Echo = &fleetpb.ConnectionEcho{ConnectionId: r.GetConnection().GetId(), ConnectionVersion: r.GetConnection().GetVersion()}
	}
	return resp, nil
}

func (c *countingClient) Deallocate(_ context.Context, r *fleetpb.DeallocateRequest, _ ...grpc.CallOption) (*fleetpb.DeallocateResponse, error) {
	c.record(r.GetConnection())
	return &fleetpb.DeallocateResponse{}, nil
}

func (c *countingClient) Status(_ context.Context, r *fleetpb.StatusRequest, _ ...grpc.CallOption) (*fleetpb.StatusResponse, error) {
	c.record(r.GetConnection())
	return &fleetpb.StatusResponse{Status: fleetpb.AllocationStatus_ALLOCATION_STATUS_READY}, nil
}

func (c *countingClient) Watch(_ context.Context, r *fleetpb.WatchRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[fleetpb.StatusUpdate], error) {
	c.record(r.GetConnection())
	return nil, status.Error(codes.Unimplemented, "no stream in this fake")
}

func (c *countingClient) HealthCheck(_ context.Context, r *fleetpb.HealthCheckRequest, _ ...grpc.CallOption) (*fleetpb.HealthCheckResponse, error) {
	c.record(r.GetConnection())
	return &fleetpb.HealthCheckResponse{}, nil
}

func (c *countingClient) CleanupResolution(_ context.Context, r *fleetpb.CleanupResolutionRequest, _ ...grpc.CallOption) (*fleetpb.CleanupResolutionResponse, error) {
	c.record(r.GetConnection())
	return &fleetpb.CleanupResolutionResponse{}, nil
}

func (c *countingClient) ListServers(_ context.Context, r *fleetpb.ListServersRequest, _ ...grpc.CallOption) (*fleetpb.ListServersResponse, error) {
	c.record(r.GetConnection())
	return &fleetpb.ListServersResponse{}, nil
}

func (c *countingClient) TestConnection(_ context.Context, r *fleetpb.TestConnectionRequest, _ ...grpc.CallOption) (*fleetpb.TestConnectionResponse, error) {
	c.record(r.GetConnection())
	return &fleetpb.TestConnectionResponse{}, nil
}

func (c *countingClient) ForgetConnection(_ context.Context, _ *fleetpb.ForgetConnectionRequest, _ ...grpc.CallOption) (*fleetpb.ForgetConnectionResponse, error) {
	c.record(nil)
	return &fleetpb.ForgetConnectionResponse{}, nil
}

// connectionCalls runs each backend call with conn.
func connectionCalls(conn *fleet.Connection) map[string]func(*grpcClient) error {
	ctx := context.Background()
	return map[string]func(*grpcClient) error{
		"allocate": func(c *grpcClient) error {
			_, err := c.Allocate(ctx, conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})
			return err
		},
		"deallocate": func(c *grpcClient) error { return c.Deallocate(ctx, conn, 1, "ref") },
		"status": func(c *grpcClient) error {
			_, err := c.Status(ctx, conn, 1, "ref")
			return err
		},
		"watch": func(c *grpcClient) error {
			_, err := c.Watch(ctx, conn, 1, "ref")
			return err
		},
		"health check": func(c *grpcClient) error { return c.HealthCheck(ctx, conn) },
		"cleanup":      func(c *grpcClient) error { return c.CleanupResolution(ctx, conn, 2, "mm_1", nil) },
		"list": func(c *grpcClient) error {
			_, err := c.ListServers(ctx, conn)
			return err
		},
	}
}

const versionMarker = "tok-VERSIONMARKER-51c2"

func markerConnection() *fleet.Connection {
	return &fleet.Connection{
		ID: 9, Version: 3, TenantID: 1, ProjectID: 2,
		Settings: map[string]string{"api_url": "https://203.0.113.10"},
		Secrets:  fleet.Secrets{"token": versionMarker},
	}
}

// The host sends no connection for a request of another tenant or project:
// the secret of the connection must not leave the host.
func TestGRPCClient_should_send_no_connection_of_another_project(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(*grpcClient) error{
		"allocate for another project": func(c *grpcClient) error {
			_, err := c.Allocate(ctx, markerConnection(), fleet.AllocationRequest{TenantID: 1, ProjectID: 99})
			return err
		},
		"allocate for another tenant": func(c *grpcClient) error {
			_, err := c.Allocate(ctx, markerConnection(), fleet.AllocationRequest{TenantID: 99, ProjectID: 2})
			return err
		},
		"cleanup for another project": func(c *grpcClient) error {
			return c.CleanupResolution(ctx, markerConnection(), 99, "mm_1", nil)
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			fake := &countingClient{}
			c := newGRPCClient(ctx, fake, 2)

			err := call(c)

			assert.Equal(t, []any{true, 0}, []any{errors.Is(err, ErrConnectionOfOtherProject), fake.sent})
		})
	}
}

func TestGRPCClient_below_version_2_should_refuse_a_connection_before_any_request(t *testing.T) {
	for _, version := range []int{0, 1} {
		for name, call := range connectionCalls(markerConnection()) {
			t.Run(name, func(t *testing.T) {
				fake := &countingClient{}
				c := newGRPCClient(context.Background(), fake, version)

				err := call(c)

				assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrPluginTooOld), fake.sent})
			})
		}
	}
}

func TestGRPCClient_at_version_2_should_send_the_connection_in_each_request(t *testing.T) {
	for name, call := range connectionCalls(markerConnection()) {
		t.Run(name, func(t *testing.T) {
			fake := &countingClient{}
			c := newGRPCClient(context.Background(), fake, 2)

			_ = call(c)

			require.Len(t, fake.conns, 1)
			got := fake.conns[0]
			assert.Equal(t,
				[]any{int64(9), int64(3), int64(1), int64(2), "https://203.0.113.10", versionMarker},
				[]any{got.GetId(), got.GetVersion(), got.GetTenantId(), got.GetProjectId(), got.GetSettings()["api_url"], got.GetSecrets()["token"]})
		})
	}
}

func TestGRPCClient_without_a_connection_should_send_no_connection_field(t *testing.T) {
	for name, call := range connectionCalls(nil) {
		t.Run(name, func(t *testing.T) {
			fake := &countingClient{}
			c := newGRPCClient(context.Background(), fake, 2)

			_ = call(c)

			assert.Equal(t, []*fleetpb.Connection{nil}, fake.conns)
		})
	}
}

func TestGRPCClient_should_send_its_own_address_allow_list(t *testing.T) {
	fake := &countingClient{}
	c := newGRPCClient(context.Background(), fake, 2)
	c.allowedCIDRs = []string{"127.0.0.0/8"}
	conn := markerConnection()
	conn.AllowedCIDRs = []string{"0.0.0.0/0"}

	_, _ = c.Allocate(context.Background(), conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.Equal(t, []string{"127.0.0.0/8"}, fake.conns[0].GetAllowedCidrs())
}

func TestGRPCClient_should_send_its_own_allowed_ports(t *testing.T) {
	fake := &countingClient{}
	c := newGRPCClient(context.Background(), fake, 2)
	c.allowedPorts = []uint16{8443}
	conn := markerConnection()
	conn.AllowedPorts = []uint16{22}

	_, _ = c.Allocate(context.Background(), conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.Equal(t, []uint32{8443}, fake.conns[0].GetAllowedPorts())
}

// A port out of range in the message is dropped: the policy of the plugin
// then never holds it.
func TestPlugin_should_pass_the_allowed_ports_to_the_backend(t *testing.T) {
	impl := &connectionImpl{}
	srv := newGRPCServer(impl, 2)

	_, err := srv.Allocate(context.Background(), &fleetpb.AllocateRequest{
		Request:    &fleetpb.AllocationRequest{TenantId: 1, ProjectId: 2},
		Connection: &fleetpb.Connection{Id: 9, Version: 3, TenantId: 1, ProjectId: 2, AllowedPorts: []uint32{8443, 0, 70000}},
	})

	require.NoError(t, err)
	assert.Equal(t, []uint16{8443}, impl.got[0].AllowedPorts)
}

// connectionImpl is a plugin backend that serves project connections and
// records the connection of each call.
type connectionImpl struct {
	fakeBackend
	got    []*fleet.Connection
	fields []fleet.ConnectionField
	result fleet.TestResult
	forgot []int64
}

func (b *connectionImpl) Allocate(_ context.Context, conn *fleet.Connection, _ fleet.AllocationRequest) (*fleet.Allocation, error) {
	b.got = append(b.got, conn)
	return &fleet.Allocation{BackendRef: "ref-1", Status: fleet.StatusReady}, nil
}

func (b *connectionImpl) CleanupResolution(_ context.Context, conn *fleet.Connection, _ int64, _ string, _ map[string]string) error {
	b.got = append(b.got, conn)
	return nil
}

func (b *connectionImpl) Fields() []fleet.ConnectionField { return b.fields }

func (b *connectionImpl) TestConnection(_ context.Context, conn *fleet.Connection) (fleet.TestResult, error) {
	b.got = append(b.got, conn)
	return b.result, nil
}

func (b *connectionImpl) ForgetConnection(_ context.Context, id int64) error {
	b.forgot = append(b.forgot, id)
	return nil
}

// requiredSecretFields is a field list with a required secret and a required
// key pair, and an optional secret.
func requiredSecretFields() []fleet.ConnectionField {
	return []fleet.ConnectionField{
		{Key: "api_url", Label: "API URL", Type: fleet.FieldURL, Required: true},
		{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true},
		{Key: "access_key", Label: "Access key", Type: fleet.FieldKeyPair, Required: true},
		{Key: "extra", Label: "Extra", Type: fleet.FieldSecret},
	}
}

// A connection that lacks a required secret never leaves the host: a plugin
// could serve it with other credentials, such as those of its own cluster.
func TestGRPCClient_should_refuse_a_connection_that_lacks_a_required_secret_before_any_request(t *testing.T) {
	cases := map[string]fleet.Secrets{
		"no secrets":         nil,
		"no token":           {"access_key": "k"},
		"empty token":        {"token": "", "access_key": "k"},
		"no key pair key":    {"token": versionMarker},
		"empty key pair key": {"token": versionMarker, "access_key": ""},
	}
	for name, secrets := range cases {
		for call := range connectionCalls(nil) {
			t.Run(name+"/"+call, func(t *testing.T) {
				fake := &countingClient{}
				c := newGRPCClient(context.Background(), fake, 2)
				c.fields = requiredSecretFields()
				conn := markerConnection()
				conn.Secrets = secrets

				err := connectionCalls(conn)[call](c)

				assert.ErrorIs(t, err, ErrMissingSecret)
				assert.ErrorIs(t, err, fleet.ErrConnectionCredentials)
				assert.Zero(t, fake.sent, "a request left the host")
			})
		}
		t.Run(name+"/test", func(t *testing.T) {
			fake := &countingClient{}
			c := newGRPCClient(context.Background(), fake, 2)
			c.fields = requiredSecretFields()
			conn := markerConnection()
			conn.Secrets = secrets

			_, err := c.TestConnection(context.Background(), conn)

			assert.Equal(t, []any{true, 0}, []any{errors.Is(err, ErrMissingSecret), fake.sent})
		})
	}
}

// A plugin update can change the type of a stored key. A credential must
// never travel as a plain setting, and a plain setting that is now a secret
// must not be sent as one: the connection stops working until an owner saves
// it again.
func TestGRPCClient_should_refuse_a_stored_key_whose_field_type_changed(t *testing.T) {
	cases := map[string]struct {
		settings map[string]string
		secrets  fleet.Secrets
	}{
		"secret stored plain":  {settings: map[string]string{"api_url": "https://203.0.113.10", "extra": "plain"}, secrets: fleet.Secrets{"token": versionMarker, "access_key": "k"}},
		"plain stored secret":  {settings: map[string]string{}, secrets: fleet.Secrets{"token": versionMarker, "access_key": "k", "api_url": "https://203.0.113.10"}},
		"secret in both forms": {settings: map[string]string{"api_url": "https://203.0.113.10", "token": "plain"}, secrets: fleet.Secrets{"token": versionMarker, "access_key": "k"}},
	}
	for name, tc := range cases {
		for call := range connectionCalls(nil) {
			t.Run(name+"/"+call, func(t *testing.T) {
				fake := &countingClient{}
				c := newGRPCClient(context.Background(), fake, 2)
				c.fields = requiredSecretFields()
				conn := markerConnection()
				conn.Settings, conn.Secrets = tc.settings, tc.secrets

				err := connectionCalls(conn)[call](c)

				assert.ErrorIs(t, err, ErrFieldTypeChanged)
				assert.Zero(t, fake.sent, "a request left the host")
			})
		}
	}
}

// A key pair keeps its key id in the settings and its secret key in the
// credentials, under one field key.
func TestGRPCClient_should_send_a_key_pair_stored_in_both_forms(t *testing.T) {
	fake := &countingClient{echo: true}
	c := newGRPCClient(context.Background(), fake, 2)
	c.fields = requiredSecretFields()
	conn := markerConnection()
	conn.Settings = map[string]string{"api_url": "https://203.0.113.10", "access_key": "key-id"}
	conn.Secrets = fleet.Secrets{"token": versionMarker, "access_key": "k"}

	_, err := c.Allocate(context.Background(), conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.NoError(t, err)
}

func TestGRPCClient_should_send_a_connection_without_an_optional_secret(t *testing.T) {
	fake := &countingClient{echo: true}
	c := newGRPCClient(context.Background(), fake, 2)
	c.fields = requiredSecretFields()
	conn := markerConnection()
	conn.Secrets = fleet.Secrets{"token": versionMarker, "access_key": "k"}

	_, err := c.Allocate(context.Background(), conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.Equal(t, []any{nil, 1}, []any{err, fake.sent})
}

// The plugin side keeps the same rule on each connection call, for a host
// that does not.
func TestPlugin_should_refuse_a_connection_that_lacks_a_required_secret(t *testing.T) {
	ctx := context.Background()
	conn := &fleetpb.Connection{Id: 9, TenantId: 1, ProjectId: 2, Secrets: map[string]string{"token": versionMarker, "access_key": ""}}
	calls := map[string]func(s *grpcServer) error{
		"allocate": func(s *grpcServer) error {
			_, err := s.Allocate(ctx, &fleetpb.AllocateRequest{Request: &fleetpb.AllocationRequest{TenantId: 1, ProjectId: 2}, Connection: conn})
			return err
		},
		"deallocate": func(s *grpcServer) error {
			_, err := s.Deallocate(ctx, &fleetpb.DeallocateRequest{Connection: conn})
			return err
		},
		"status": func(s *grpcServer) error {
			_, err := s.Status(ctx, &fleetpb.StatusRequest{Connection: conn})
			return err
		},
		"health check": func(s *grpcServer) error {
			_, err := s.HealthCheck(ctx, &fleetpb.HealthCheckRequest{Connection: conn})
			return err
		},
		"cleanup": func(s *grpcServer) error {
			_, err := s.CleanupResolution(ctx, &fleetpb.CleanupResolutionRequest{ProjectId: 2, Connection: conn})
			return err
		},
		"list": func(s *grpcServer) error {
			_, err := s.ListServers(ctx, &fleetpb.ListServersRequest{Connection: conn})
			return err
		},
		"test": func(s *grpcServer) error {
			_, err := s.TestConnection(ctx, &fleetpb.TestConnectionRequest{Connection: conn})
			return err
		},
		"watch": func(s *grpcServer) error {
			return s.Watch(&fleetpb.WatchRequest{Connection: conn}, nil)
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			impl := &connectionImpl{fields: requiredSecretFields()}

			err := call(newGRPCServer(impl, 2))

			assert.Equal(t, []any{codes.Unauthenticated, 0}, []any{status.Code(err), len(impl.got)})
		})
	}
}

func TestPlugin_should_pass_the_connection_of_the_request_to_the_backend(t *testing.T) {
	impl := &connectionImpl{}
	srv := newGRPCServer(impl, 2)

	_, err := srv.Allocate(context.Background(), &fleetpb.AllocateRequest{
		Request:    &fleetpb.AllocationRequest{TenantId: 1, ProjectId: 2},
		Connection: &fleetpb.Connection{Id: 9, Version: 3, TenantId: 1, ProjectId: 2, Secrets: map[string]string{"token": versionMarker}, AllowedCidrs: []string{"127.0.0.0/8"}},
	})

	require.NoError(t, err)
	got := impl.got[0]
	assert.Equal(t, []any{int64(9), int64(3), versionMarker, []string{"127.0.0.0/8"}}, []any{got.ID, got.Version, got.Secrets["token"], got.AllowedCIDRs})
}

func TestPlugin_at_version_1_should_refuse_a_request_with_a_connection(t *testing.T) {
	impl := &connectionImpl{}
	srv := newGRPCServer(impl, 1)

	_, err := srv.Allocate(context.Background(), &fleetpb.AllocateRequest{
		Request:    &fleetpb.AllocationRequest{TenantId: 1, ProjectId: 2},
		Connection: &fleetpb.Connection{Id: 9, TenantId: 1, ProjectId: 2},
	})

	assert.Equal(t, []any{codes.FailedPrecondition, 0}, []any{status.Code(err), len(impl.got)})
}

func TestPlugin_should_refuse_a_connection_for_a_backend_that_cannot_serve_one(t *testing.T) {
	impl := &fakeBackend{allocate: func(fleet.AllocationRequest) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "ref-1"}, nil
	}}
	srv := newGRPCServer(impl, 2)

	_, err := srv.Allocate(context.Background(), &fleetpb.AllocateRequest{
		Request:    &fleetpb.AllocationRequest{TenantId: 1, ProjectId: 2},
		Connection: &fleetpb.Connection{Id: 9, TenantId: 1, ProjectId: 2},
	})

	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestPlugin_should_refuse_a_connection_of_another_project(t *testing.T) {
	cases := map[string]*fleetpb.Connection{
		"another project": {Id: 9, TenantId: 1, ProjectId: 3},
		"another tenant":  {Id: 9, TenantId: 4, ProjectId: 2},
	}
	for name, conn := range cases {
		t.Run(name, func(t *testing.T) {
			impl := &connectionImpl{}
			srv := newGRPCServer(impl, 2)

			_, err := srv.Allocate(context.Background(), &fleetpb.AllocateRequest{
				Request: &fleetpb.AllocationRequest{TenantId: 1, ProjectId: 2}, Connection: conn,
			})

			assert.Equal(t, []any{codes.FailedPrecondition, 0}, []any{status.Code(err), len(impl.got)})
		})
	}
}

func TestPlugin_cleanup_should_refuse_a_connection_of_another_project(t *testing.T) {
	impl := &connectionImpl{}
	srv := newGRPCServer(impl, 2)

	_, err := srv.CleanupResolution(context.Background(), &fleetpb.CleanupResolutionRequest{
		ProjectId: 2, ResolutionId: "mm_1", Connection: &fleetpb.Connection{Id: 9, TenantId: 1, ProjectId: 3},
	})

	assert.Equal(t, []any{codes.FailedPrecondition, 0}, []any{status.Code(err), len(impl.got)})
}
