package plugin

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// countingClient counts each request that would leave the host. Any method
// it does not override panics, so a call it does not know about also fails
// the test.
type countingClient struct {
	fleetpb.FleetBackendClient
	sent int
}

func (c *countingClient) Allocate(context.Context, *fleetpb.AllocateRequest, ...grpc.CallOption) (*fleetpb.AllocateResponse, error) {
	c.sent++
	return &fleetpb.AllocateResponse{}, nil
}

func (c *countingClient) Deallocate(context.Context, *fleetpb.DeallocateRequest, ...grpc.CallOption) (*fleetpb.DeallocateResponse, error) {
	c.sent++
	return &fleetpb.DeallocateResponse{}, nil
}

func (c *countingClient) Status(context.Context, *fleetpb.StatusRequest, ...grpc.CallOption) (*fleetpb.StatusResponse, error) {
	c.sent++
	return &fleetpb.StatusResponse{}, nil
}

func (c *countingClient) Watch(context.Context, *fleetpb.WatchRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[fleetpb.StatusUpdate], error) {
	c.sent++
	return nil, nil
}

func (c *countingClient) HealthCheck(context.Context, *fleetpb.HealthCheckRequest, ...grpc.CallOption) (*fleetpb.HealthCheckResponse, error) {
	c.sent++
	return &fleetpb.HealthCheckResponse{}, nil
}

func (c *countingClient) CleanupResolution(context.Context, *fleetpb.CleanupResolutionRequest, ...grpc.CallOption) (*fleetpb.CleanupResolutionResponse, error) {
	c.sent++
	return &fleetpb.CleanupResolutionResponse{}, nil
}

func (c *countingClient) ListServers(context.Context, *fleetpb.ListServersRequest, ...grpc.CallOption) (*fleetpb.ListServersResponse, error) {
	c.sent++
	return &fleetpb.ListServersResponse{}, nil
}

// connectionCalls runs each backend call with a connection.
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

func markerConnection() *fleet.Connection {
	return &fleet.Connection{
		ID: 9, Version: 3, TenantID: 1, ProjectID: 2,
		Settings: map[string]string{"api_url": "https://203.0.113.10"},
		Secrets:  fleet.Secrets{"token": "tok-VERSIONMARKER-51c2"},
	}
}

func TestGRPCClient_at_version_1_should_refuse_a_connection_before_any_request(t *testing.T) {
	for name, call := range connectionCalls(markerConnection()) {
		t.Run(name, func(t *testing.T) {
			fake := &countingClient{}
			c := newGRPCClient(context.Background(), fake)

			err := call(c)

			assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrPluginTooOld), fake.sent})
		})
	}
}
