package plugin

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// A call that the host refuses before any request to the plugin process is
// no plugin call: a watcher (and the cleanup job) sees none.
func TestPluginCall_should_not_be_noted_when_the_host_refuses(t *testing.T) {
	refusals := map[string]func(t *testing.T) fleet.Backend{
		"no live plugin": func(*testing.T) fleet.Backend { return &Supervisor{} },
		"plugin too old": func(t *testing.T) fleet.Backend {
			c, cleanup := dialBufconn(t, &fakeBackend{})
			t.Cleanup(cleanup)
			c.version = 1
			return c
		},
		"field list refused": func(t *testing.T) fleet.Backend {
			c, cleanup := dialBufconn(t, &fakeBackend{})
			t.Cleanup(cleanup)
			c.fieldsErr = ErrCannotServeConnections
			return c
		},
		"field type changed": func(t *testing.T) fleet.Backend {
			c, cleanup := dialBufconn(t, &fakeBackend{})
			t.Cleanup(cleanup)
			c.fields = []fleet.ConnectionField{{Key: "api_url", Type: fleet.FieldURL}, {Key: "token", Type: fleet.FieldText}}
			return c
		},
		"missing secret": func(t *testing.T) fleet.Backend {
			c, cleanup := dialBufconn(t, &fakeBackend{})
			t.Cleanup(cleanup)
			c.fields = []fleet.ConnectionField{
				{Key: "api_url", Type: fleet.FieldURL}, {Key: "token", Type: fleet.FieldSecret},
				{Key: "other", Type: fleet.FieldSecret, Required: true},
			}
			return c
		},
	}
	for name, backend := range refusals {
		t.Run(name, func(t *testing.T) {
			b := backend(t)
			ctx, started := fleet.WatchPluginCall(context.Background())

			err := b.Deallocate(ctx, markerConnection(), 1, "ref-1")

			assert.Equal(t, []bool{true, false}, []bool{err != nil, started()})
		})
	}
}

// A request that goes to the plugin process is a plugin call, for each of
// the eight requests of the plugin client. The answer of the plugin does not
// matter here: only that the request was sent.
func TestPluginCall_should_be_noted_when_the_request_goes_to_the_plugin(t *testing.T) {
	calls := map[string]func(ctx context.Context, c *grpcClient){
		"allocate": func(ctx context.Context, c *grpcClient) {
			_, _ = c.Allocate(ctx, nil, fleet.AllocationRequest{TenantID: 1, ProjectID: 2, Capacity: 1})
		},
		"deallocate": func(ctx context.Context, c *grpcClient) { _ = c.Deallocate(ctx, nil, 1, "ref-1") },
		"status": func(ctx context.Context, c *grpcClient) {
			_, _ = c.Status(ctx, nil, 1, "ref-1")
		},
		"watch": func(ctx context.Context, c *grpcClient) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			_, _ = c.Watch(ctx, nil, 1, "ref-1")
		},
		"health check": func(ctx context.Context, c *grpcClient) { _ = c.HealthCheck(ctx, nil) },
		"cleanup resolution": func(ctx context.Context, c *grpcClient) {
			_ = c.CleanupResolution(ctx, nil, 2, "res-1", nil)
		},
		"list servers": func(ctx context.Context, c *grpcClient) {
			_, _ = c.ListServers(ctx, nil)
		},
		"test connection": func(ctx context.Context, c *grpcClient) {
			_, _ = c.TestConnection(ctx, markerConnection())
		},
	}
	refused := errors.New("refused by the plugin")
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			c, cleanup := dialBufconn(t, &fakeBackend{
				allocate:    func(fleet.AllocationRequest) (*fleet.Allocation, error) { return nil, refused },
				deallocate:  func(fleet.AllocationID, string) error { return refused },
				statusFn:    func() (fleet.Status, error) { return fleet.StatusPending, refused },
				watchFn:     func() (<-chan fleet.StatusUpdate, error) { return nil, refused },
				healthCheck: func() error { return refused },
			})
			t.Cleanup(cleanup)
			ctx, started := fleet.WatchPluginCall(context.Background())

			call(ctx, c)

			assert.True(t, started())
		})
	}
}

// The plugin client and the supervisor note their own calls, so the manager
// does not note a refusal of the host as a call.
func TestPluginBackends_should_note_their_own_calls(t *testing.T) {
	var c, s any = &grpcClient{}, &Supervisor{}
	_, clientNotes := c.(fleet.PluginCallNoter)
	_, supervisorNotes := s.(fleet.PluginCallNoter)

	assert.Equal(t, []bool{true, true}, []bool{clientNotes, supervisorNotes})
}
