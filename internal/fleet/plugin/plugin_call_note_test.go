package plugin

import (
	"context"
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

// A request that goes to the plugin process is a plugin call.
func TestPluginCall_should_be_noted_when_the_request_goes_to_the_plugin(t *testing.T) {
	c, cleanup := dialBufconn(t, &fakeBackend{})
	t.Cleanup(cleanup)
	ctx, started := fleet.WatchPluginCall(context.Background())

	err := c.Deallocate(ctx, nil, 1, "ref-1")

	assert.Equal(t, []any{nil, true}, []any{err, started()})
}

// The plugin client and the supervisor note their own calls, so the manager
// does not note a refusal of the host as a call.
func TestPluginBackends_should_note_their_own_calls(t *testing.T) {
	var c, s any = &grpcClient{}, &Supervisor{}
	_, clientNotes := c.(fleet.PluginCallNoter)
	_, supervisorNotes := s.(fleet.PluginCallNoter)

	assert.Equal(t, []bool{true, true}, []bool{clientNotes, supervisorNotes})
}
