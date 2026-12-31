package plugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// pluginText is a text that a plugin chose. It must never reach a caller of
// a connection call.
const pluginText = "plugin-chosen-text-7a1e"

// statusServer is a plugin that answers each call with a fixed status, and
// each Watch with one update that carries a plugin text.
type statusServer struct {
	fleetpb.UnimplementedFleetBackendServer
	st *status.Status
}

func (s *statusServer) Allocate(context.Context, *fleetpb.AllocateRequest) (*fleetpb.AllocateResponse, error) {
	return nil, s.st.Err()
}

func (s *statusServer) Deallocate(context.Context, *fleetpb.DeallocateRequest) (*fleetpb.DeallocateResponse, error) {
	return nil, s.st.Err()
}

func (s *statusServer) TestConnection(context.Context, *fleetpb.TestConnectionRequest) (*fleetpb.TestConnectionResponse, error) {
	return nil, s.st.Err()
}

func (s *statusServer) ForgetConnection(context.Context, *fleetpb.ForgetConnectionRequest) (*fleetpb.ForgetConnectionResponse, error) {
	return nil, s.st.Err()
}

// Watch sends one failed update that names the connection of the request.
func (s *statusServer) Watch(req *fleetpb.WatchRequest, stream fleetpb.FleetBackend_WatchServer) error {
	var echo *fleetpb.ConnectionEcho
	if c := req.GetConnection(); c != nil {
		echo = &fleetpb.ConnectionEcho{ConnectionId: c.GetId(), ConnectionVersion: c.GetVersion()}
	}
	return stream.Send(&fleetpb.StatusUpdate{Status: fleetpb.AllocationStatus_ALLOCATION_STATUS_FAILED, ErrorMessage: pluginText, Echo: echo})
}

// dialServer connects a version 2 host client to srv.
func dialServer(t *testing.T, srv fleetpb.FleetBackendServer) *grpcClient {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	gs := grpc.NewServer()
	fleetpb.RegisterFleetBackendServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	cc, err := grpc.NewClient(
		"passthrough://bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = cc.Close()
		gs.Stop()
	})
	return newGRPCClient(context.Background(), fleetpb.NewFleetBackendClient(cc), ProtocolV2)
}

func withReason(t *testing.T, code codes.Code, reason string) *status.Status {
	t.Helper()
	st := status.New(code, pluginText)
	if reason == "" {
		return st
	}
	st, err := st.WithDetails(&fleetpb.ErrorReason{Reason: reason})
	require.NoError(t, err)
	return st
}

func TestGRPCClient_connection_call_should_map_each_code_to_a_fixed_error(t *testing.T) {
	cases := []struct {
		name   string
		code   codes.Code
		reason string
		want   error
	}{
		{"address", codes.PermissionDenied, "address", fleet.ErrConnectionAddressRefused},
		{"permission denied without a reason", codes.PermissionDenied, "", fleet.ErrConnectionPlugin},
		{"unavailable", codes.Unavailable, "", fleet.ErrConnectionUnreachable},
		{"unauthenticated", codes.Unauthenticated, "", fleet.ErrConnectionCredentials},
		{"permissions", codes.FailedPrecondition, "permissions", fleet.ErrConnectionPermissions},
		{"tls", codes.FailedPrecondition, "tls", fleet.ErrConnectionTLS},
		{"unknown reason", codes.FailedPrecondition, "other", fleet.ErrConnectionPlugin},
		{"failed precondition without a reason", codes.FailedPrecondition, "", fleet.ErrConnectionPlugin},
		{"deadline while the caller is live", codes.DeadlineExceeded, "", fleet.ErrConnectionTimeout},
		{"internal", codes.Internal, "", fleet.ErrConnectionPlugin},
		{"unknown", codes.Unknown, "", fleet.ErrConnectionPlugin},
		{"cancelled while the caller is live", codes.Canceled, "", fleet.ErrConnectionPlugin},
		{"not found without an echo", codes.NotFound, "", fleet.ErrConnectionNotUsed},
		{"unimplemented without an echo", codes.Unimplemented, "", fleet.ErrConnectionNotUsed},
		{"resource exhausted", codes.ResourceExhausted, "", fleet.ErrCapacity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := dialServer(t, &statusServer{st: withReason(t, tc.code, tc.reason)})
			c.logger = slog.New(slog.DiscardHandler)

			_, err := c.Allocate(context.Background(), markerConnection(), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

			assert.Equal(t, []any{true, tc.want.Error()}, []any{errors.Is(err, tc.want), errText(err)})
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestGRPCClient_connection_calls_should_not_return_the_plugin_text(t *testing.T) {
	c := dialServer(t, &statusServer{st: withReason(t, codes.Internal, "")})
	c.logger = slog.New(slog.DiscardHandler)
	conn := markerConnection()
	calls := map[string]func() error{
		"deallocate": func() error { return c.Deallocate(context.Background(), conn, 1, "ref") },
		"test": func() error {
			_, err := c.TestConnection(context.Background(), conn)
			return err
		},
		"forget": func() error { return c.ForgetConnection(context.Background(), conn.ID) },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()

			assert.Equal(t, fleet.ErrConnectionPlugin.Error(), errText(err))
		})
	}
}

func TestGRPCClient_connection_call_after_the_caller_is_done_should_return_the_context_error_only(t *testing.T) {
	c := dialServer(t, &statusServer{st: withReason(t, codes.DeadlineExceeded, "")})
	c.logger = slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	_, err := c.Allocate(ctx, markerConnection(), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.Equal(t, context.DeadlineExceeded.Error(), errText(err))
}

func TestGRPCClient_connection_call_should_log_the_plugin_text_without_the_secrets(t *testing.T) {
	st := status.New(codes.Internal, pluginText+" token="+versionMarker)
	c := dialServer(t, &statusServer{st: st})
	var buf bytes.Buffer
	c.logger = slog.New(slog.NewTextHandler(&buf, nil))

	_, _ = c.Allocate(context.Background(), markerConnection(), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.Equal(t, []bool{true, true, false}, []bool{
		bytes.Contains(buf.Bytes(), []byte(pluginText)),
		bytes.Contains(buf.Bytes(), []byte("connection_id=9")),
		bytes.Contains(buf.Bytes(), []byte(versionMarker)),
	})
}

func TestGRPCClient_connection_call_should_cap_the_logged_plugin_text(t *testing.T) {
	st := status.New(codes.Internal, string(bytes.Repeat([]byte("x"), 10000)))
	c := dialServer(t, &statusServer{st: st})
	var buf bytes.Buffer
	c.logger = slog.New(slog.NewTextHandler(&buf, nil))

	_, _ = c.Allocate(context.Background(), markerConnection(), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.Less(t, buf.Len(), 2000)
}

func TestGRPCClient_watch_with_a_connection_should_not_return_the_plugin_text(t *testing.T) {
	c := dialServer(t, &statusServer{st: status.New(codes.OK, "")})
	c.logger = slog.New(slog.DiscardHandler)

	ch, err := c.Watch(context.Background(), markerConnection(), 1, "ref")
	require.NoError(t, err)
	upd := <-ch

	assert.Equal(t, fleet.ErrConnectionPlugin.Error(), errText(upd.Err))
}

func TestGRPCClient_watch_without_a_connection_should_keep_the_plugin_text(t *testing.T) {
	c := dialServer(t, &statusServer{st: status.New(codes.OK, "")})

	ch, err := c.Watch(context.Background(), nil, 1, "ref")
	require.NoError(t, err)
	upd := <-ch

	assert.Equal(t, pluginText, errText(upd.Err))
}

func TestGRPCClient_call_without_a_connection_should_keep_the_plugin_text(t *testing.T) {
	c := dialServer(t, &statusServer{st: status.New(codes.Internal, pluginText)})

	_, err := c.Allocate(context.Background(), nil, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.Equal(t, pluginText, errText(err))
}

// failingImpl is a plugin backend whose calls fail with err.
type failingImpl struct {
	connectionImpl
	err error
}

func (b *failingImpl) Allocate(context.Context, *fleet.Connection, fleet.AllocationRequest) (*fleet.Allocation, error) {
	return nil, b.err
}

func TestPlugin_connection_errors_should_reach_the_host_as_their_class(t *testing.T) {
	for _, want := range []error{
		fleet.ErrConnectionAddressRefused, fleet.ErrConnectionUnreachable, fleet.ErrConnectionCredentials,
		fleet.ErrConnectionPermissions, fleet.ErrConnectionTLS, fleet.ErrConnectionTimeout, fleet.ErrConnectionPlugin,
	} {
		t.Run(fleet.ConnectionErrorClass(want), func(t *testing.T) {
			c, cleanup := dialBufconn(t, &failingImpl{err: fmt.Errorf("dial 203.0.113.10: %w", want)})
			defer cleanup()
			c.logger = slog.New(slog.DiscardHandler)

			_, err := c.Allocate(context.Background(), markerConnection(), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

			assert.Equal(t, []any{true, want.Error()}, []any{errors.Is(err, want), errText(err)})
		})
	}
}
