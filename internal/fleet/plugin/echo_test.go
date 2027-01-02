package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// The answers of countingClient name no connection, as the answers of a
// plugin built from a proto without the connection field.
func TestGRPCClient_should_refuse_an_answer_that_does_not_name_the_connection(t *testing.T) {
	calls := connectionCalls(markerConnection())
	delete(calls, "watch")
	calls["test connection"] = func(c *grpcClient) error {
		_, err := c.TestConnection(context.Background(), markerConnection())
		return err
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			c := newGRPCClient(context.Background(), &countingClient{}, 2)

			err := call(c)

			assert.ErrorIs(t, err, fleet.ErrConnectionNotUsed)
		})
	}
}

// A test of values that are not saved yet has connection id 0. An answer
// with no echo reads as id 0 and version 0, so the host must not let those
// match: it would pass a test that ran on the cluster of the plugin.
func TestGRPCClient_test_of_an_unsaved_connection_should_refuse_an_answer_with_no_echo(t *testing.T) {
	conn := markerConnection()
	conn.ID, conn.Version = 0, 0
	c := newGRPCClient(context.Background(), &countingClient{}, 2)

	_, err := c.TestConnection(context.Background(), conn)

	assert.ErrorIs(t, err, fleet.ErrConnectionNotUsed)
}

// The plugin reads the connection of an unsaved test and names it back.
func TestGRPCServer_test_of_an_unsaved_connection_should_pass_with_the_echo(t *testing.T) {
	impl := &connectionImpl{fields: []fleet.ConnectionField{{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true}}}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()
	conn := markerConnection()
	conn.ID, conn.Version = 0, 0

	_, err := c.TestConnection(context.Background(), conn)

	assert.NoError(t, err)
}

// echoClient answers each call with a status, with or without the echo of
// the marker connection.
type echoClient struct {
	countingClient
	code codes.Code
	echo *fleetpb.ConnectionEcho
}

func (c *echoClient) err() error {
	st := status.New(c.code, "plugin text")
	if c.echo == nil {
		return st.Err()
	}
	withEcho, err := st.WithDetails(c.echo)
	if err != nil {
		panic(err)
	}
	return withEcho.Err()
}

func (c *echoClient) Deallocate(context.Context, *fleetpb.DeallocateRequest, ...grpc.CallOption) (*fleetpb.DeallocateResponse, error) {
	return nil, c.err()
}

func (c *echoClient) Status(context.Context, *fleetpb.StatusRequest, ...grpc.CallOption) (*fleetpb.StatusResponse, error) {
	return nil, c.err()
}

func (c *echoClient) CleanupResolution(context.Context, *fleetpb.CleanupResolutionRequest, ...grpc.CallOption) (*fleetpb.CleanupResolutionResponse, error) {
	return nil, c.err()
}

// NotFound and Unimplemented make a caller skip a stop or end a row. On a
// call with a connection they count only with the echo. A state call that
// answers NotFound with the echo says that the server is gone on the
// connection, so the cleanup job can end its row.
func TestGRPCClient_should_accept_not_found_or_unimplemented_only_with_the_echo(t *testing.T) {
	marker := &fleetpb.ConnectionEcho{ConnectionId: 9, ConnectionVersion: 3}
	other := &fleetpb.ConnectionEcho{ConnectionId: 9, ConnectionVersion: 2}
	ctx := context.Background()
	deallocate := func(c *grpcClient) error { return c.Deallocate(ctx, markerConnection(), 1, "ref") }
	cleanup := func(c *grpcClient) error { return c.CleanupResolution(ctx, markerConnection(), 2, "mm_1", nil) }
	statusCall := func(c *grpcClient) error {
		_, err := c.Status(ctx, markerConnection(), 1, "ref")
		return err
	}
	tests := []struct {
		name string
		code codes.Code
		echo *fleetpb.ConnectionEcho
		call func(*grpcClient) error
		want error
	}{
		{"deallocate not found with the echo", codes.NotFound, marker, deallocate, fleet.ErrNotFound},
		{"deallocate not found without an echo", codes.NotFound, nil, deallocate, fleet.ErrConnectionNotUsed},
		{"deallocate not found with another version", codes.NotFound, other, deallocate, fleet.ErrConnectionNotUsed},
		{"cleanup not found with the echo", codes.NotFound, marker, cleanup, fleet.ErrNotFound},
		{"cleanup unimplemented with the echo", codes.Unimplemented, marker, cleanup, fleet.ErrUnsupported},
		{"cleanup unimplemented without an echo", codes.Unimplemented, nil, cleanup, fleet.ErrConnectionNotUsed},
		{"status not found with the echo", codes.NotFound, marker, statusCall, fleet.ErrNotFound},
		{"status not found without an echo", codes.NotFound, nil, statusCall, fleet.ErrConnectionNotUsed},
		{"status unimplemented with the echo", codes.Unimplemented, marker, statusCall, fleet.ErrUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newGRPCClient(ctx, &echoClient{code: tt.code, echo: tt.echo}, 2)

			err := tt.call(c)

			require.Error(t, err)
			assert.True(t, errors.Is(err, tt.want) && !errors.Is(err, otherThan(tt.want)), err.Error())
		})
	}
}

// otherThan is the error that a case must not also be: the plugin class is
// not a not found.
func otherThan(want error) error {
	if errors.Is(want, fleet.ErrConnectionPlugin) {
		return fleet.ErrNotFound
	}
	return fleet.ErrConnectionPlugin
}

// A refusal or a failure of a Watch stream is a last update with a fixed
// error, not a clean end of the stream.
func TestGRPCClient_watch_should_deliver_a_failed_stream_as_a_last_update(t *testing.T) {
	const marker = "WATCHMARKER-https://10.9.8.7"
	lacking := markerConnection()
	lacking.Secrets = fleet.Secrets{"token": versionMarker}
	tests := map[string]struct {
		conn   *fleet.Connection
		watch  func() (<-chan fleet.StatusUpdate, error)
		want   error
		fields []fleet.ConnectionField
	}{
		"required secret missing": {conn: lacking, fields: requiredSecretFields(), want: fleet.ErrConnectionCredentials},
		"plugin error": {
			conn:   markerConnection(),
			fields: []fleet.ConnectionField{{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true}},
			watch:  func() (<-chan fleet.StatusUpdate, error) { return nil, errors.New(marker) },
			want:   fleet.ErrConnectionPlugin,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			impl := &connectionImpl{fields: tt.fields}
			impl.watchFn = tt.watch
			c, cleanup := dialBufconn(t, impl)
			defer cleanup()

			ch, err := c.Watch(context.Background(), tt.conn, 1, "ref")
			require.NoError(t, err)
			upd, open := <-ch

			require.True(t, open, "the stream ended with no update")
			assert.Equal(t, []any{true, false}, []any{errors.Is(upd.Err, tt.want), strings.Contains(fmt.Sprint(upd.Err), marker)})
		})
	}
}

// The platform default keeps its earlier form: a failed stream ends with no
// update.
func TestGRPCClient_watch_without_a_connection_should_end_a_failed_stream_with_no_update(t *testing.T) {
	impl := &connectionImpl{}
	impl.watchFn = func() (<-chan fleet.StatusUpdate, error) { return nil, errors.New("watch failed") }
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	ch, err := c.Watch(context.Background(), nil, 1, "ref")
	require.NoError(t, err)
	_, open := <-ch

	assert.False(t, open, "the stream sent an update")
}

func TestGRPCServer_should_name_the_connection_in_each_answer(t *testing.T) {
	impl := &connectionImpl{fields: []fleet.ConnectionField{{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true}}}
	impl.statusFn = func() (fleet.Status, error) { return fleet.StatusReady, nil }
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()
	calls := connectionCalls(markerConnection())
	delete(calls, "watch")
	calls["test connection"] = func(c *grpcClient) error {
		_, err := c.TestConnection(context.Background(), markerConnection())
		return err
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call(c)

			assert.False(t, errors.Is(err, fleet.ErrConnectionNotUsed), "err: %v", err)
		})
	}
}
