//go:build integration

package jobs_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/netguard"
)

// outageResolver fails each lookup, as a DNS outage does.
type outageResolver struct{}

func (outageResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return nil, errors.New("dns: server misbehaving")
}

// hangingResolver answers no lookup until its context ends.
type hangingResolver struct{}

func (hangingResolver) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// lookupAdmin is a connection admin of w that resolves names with r.
func (w *connWorld) lookupAdmin(r netguard.Resolver) *fleet.ConnectionAdmin {
	return fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{
		Plugins: map[string]fleet.Backend{"plugin:fakeconn": w.cluster}, Grants: w.authz,
		Policy:   netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
		Resolver: r, HealthWriteTimeout: 5 * time.Second,
	})
}

// namedConnection adds a connection whose address is a name.
func (w *connWorld) namedConnection(t *testing.T) int64 {
	t.Helper()
	c, err := w.conns.Create(t.Context(), w.tenant, fleet.ConnectionCreate{
		ProjectID: w.project, Name: "named", Plugin: "fakeconn",
		Settings: map[string]string{"api_url": "https://backend.example.test"},
		Secrets:  fleet.Secrets{"token": "tok-JOBMARKER-named"},
	})
	require.NoError(t, err)
	w.cluster.servers[c.ID] = map[string]bool{}
	return c.ID
}

// A lookup of a probe that fails or is cut is a failure of the probe part
// only: the stop and reconcile parts keep their order, and the plugin gets
// no call.
func TestProbeConnections_should_record_a_failed_lookup_as_a_failure_of_the_probe_part(t *testing.T) {
	cases := []struct {
		name     string
		resolver netguard.Resolver
		health   string
	}{
		{"lookup that fails", outageResolver{}, "unreachable"},
		{"lookup that hangs", hangingResolver{}, "timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			w := newConnWorld(t)
			w.cluster.urlField = true
			c := w.namedConnection(t)

			// Act
			err := w.sweep(t, jobs.FleetConnectionOptions{Connections: w.lookupAdmin(tc.resolver), Budget: 6 * time.Second, ProbesPerRun: 20, Workers: 4, CallTimeout: 500 * time.Millisecond})

			// Assert
			assert.Equal(t,
				[]any{nil, []bool{false, false, true}, tc.health, []string(nil)},
				[]any{err, w.turnColumns(t, c), w.health(t, c), w.cluster.called()})
		})
	}
}

// A plugin whose field list is empty cannot answer now: the probe stores
// the health of a plugin that is down, with no job error and no result in
// the order of the probe part.
func TestProbeConnections_should_treat_an_empty_field_list_as_a_plugin_that_is_down(t *testing.T) {
	// Arrange
	w := newConnWorld(t)
	c := w.connection(t, "own")
	w.cluster.mu.Lock()
	w.cluster.noFields = true
	w.cluster.mu.Unlock()

	// Act
	err := w.sweep(t, jobs.FleetConnectionOptions{Connections: w.admin, Budget: 6 * time.Second, ProbesPerRun: 20, Workers: 4, CallTimeout: time.Second})

	// Assert
	assert.Equal(t,
		[]any{nil, "plugin", []bool{false, false, false}, []string(nil)},
		[]any{err, w.health(t, c), w.turnColumns(t, c), w.cluster.called()})
}

// A saved test on a plugin whose field list is empty is refused as on a
// plugin that is down, before the test budget and the plugin.
func TestSavedConnectionTest_should_treat_an_empty_field_list_as_a_plugin_that_is_down(t *testing.T) {
	// Arrange
	w := newConnWorld(t)
	w.exec(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, 'dedicated_servers', true, 'set by the test')`, w.tenant)
	c := w.connection(t, "own")
	w.cluster.mu.Lock()
	w.cluster.noFields = true
	w.cluster.mu.Unlock()

	// Act
	_, err := w.admin.TestSavedConnection(t.Context(), w.tenant, w.project, c)

	// Assert
	assert.Equal(t,
		[]any{true, "", []string(nil)},
		[]any{errors.Is(err, fleet.ErrPluginNotAllowed), w.health(t, c), w.cluster.called()}, err)
}
