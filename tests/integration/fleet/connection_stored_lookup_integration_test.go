//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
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

// lookupWorld is an example world with an admin that resolves names with r,
// and one saved connection whose address is a name.
type lookupWorld struct {
	exampleWorld
	admin *fleet.ConnectionAdmin
	id    int64
}

func newLookupWorld(t *testing.T, r netguard.Resolver, testTimeout time.Duration) lookupWorld {
	t.Helper()
	w := startExampleWorld(t)
	admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{
		Plugins: w.opts.ProjectBackends, Grants: w.authz, TestTimeout: testTimeout, ForgetTimeout: 5 * time.Second,
		HealthWriteTimeout: 5 * time.Second,
		Policy:             netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
		Resolver:           r,
	})
	c, err := w.conns.Create(context.Background(), w.tenantA, fleet.ConnectionCreate{
		ProjectID: w.a1, Name: "named", Plugin: "example",
		Settings: map[string]string{"api_url": "https://backend.example.test"},
		Secrets:  fleet.Secrets{"token": exampleToken},
	})
	require.NoError(t, err)
	return lookupWorld{exampleWorld: w, admin: admin, id: c.ID}
}

func (w lookupWorld) health(t *testing.T) string {
	t.Helper()
	var s string
	require.NoError(t, w.owner.QueryRow(context.Background(), `SELECT coalesce(health_class, '') FROM fleet_connections WHERE id = $1`, w.id).Scan(&s))
	return s
}

// A DNS outage is no refused address: the probe stores unreachable, with no
// plugin call and no failed plugin call.
func TestProbeConnection_should_store_unreachable_during_a_dns_outage(t *testing.T) {
	// Arrange
	w := newLookupWorld(t, outageResolver{}, 10*time.Second)
	ctx, started := fleet.WithJobCall(context.Background(), time.Second)

	// Act
	err := w.admin.ProbeConnection(ctx, w.tenantA, w.a1, w.id, time.Second)

	// Assert
	assert.Equal(t, []any{true, false, false, "unreachable", 0},
		[]any{errors.Is(err, fleet.ErrConnectionUnreachable), started(), fleet.JobPluginCallFailed(ctx), w.health(t), len(w.calls(t))}, err)
}

// A saved test during a DNS outage stores unreachable, with no plugin call.
func TestSavedConnectionTest_should_store_unreachable_during_a_dns_outage(t *testing.T) {
	// Arrange
	w := newLookupWorld(t, outageResolver{}, 10*time.Second)
	ctx, started := fleet.WatchPluginCall(context.Background())

	// Act
	_, err := w.admin.TestSavedConnection(ctx, w.tenantA, w.a1, w.id)

	// Assert
	assert.Equal(t, []any{true, false, "unreachable", 0},
		[]any{errors.Is(err, fleet.ErrConnectionUnreachable), started(), w.health(t), len(w.calls(t))}, err)
}

// The lookup of a probe gets the limit of one plugin call, not the three of
// the lane, and a lookup cut by that limit stores timeout.
func TestProbeConnection_should_end_a_hanging_lookup_at_one_call_timeout(t *testing.T) {
	// Arrange
	w := newLookupWorld(t, hangingResolver{}, 10*time.Second)
	callTimeout := time.Second
	lane, cancel := context.WithTimeout(context.Background(), 3*callTimeout)
	defer cancel()
	ctx, started := fleet.WithJobCall(lane, callTimeout)
	begin := time.Now()

	// Act
	err := w.admin.ProbeConnection(ctx, w.tenantA, w.a1, w.id, callTimeout)

	// Assert
	held := time.Since(begin)
	assert.Equal(t, []any{true, true, false, "timeout"},
		[]any{held < 2*callTimeout, errors.Is(err, fleet.ErrConnectionTimeout), started(), w.health(t)}, "held %s, error %v", held, err)
}

// The lookup of a saved test gets the test timeout, and a lookup cut by it
// stores timeout.
func TestSavedConnectionTest_should_end_a_hanging_lookup_at_the_test_timeout(t *testing.T) {
	// Arrange
	testTimeout := time.Second
	w := newLookupWorld(t, hangingResolver{}, testTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	begin := time.Now()

	// Act
	_, err := w.admin.TestSavedConnection(ctx, w.tenantA, w.a1, w.id)

	// Assert
	held := time.Since(begin)
	assert.Equal(t, []any{true, true, "timeout"},
		[]any{held < 2*testTimeout, errors.Is(err, fleet.ErrConnectionTimeout), w.health(t)}, "held %s, error %v", held, err)
}

// A project over its test budget causes no lookup of the stored address.
func TestSavedConnectionTest_should_not_look_up_a_name_over_the_test_budget(t *testing.T) {
	// Arrange
	r := countingResolver{n: &atomic.Int32{}}
	w := startExampleWorld(t)
	admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{
		Plugins: w.opts.ProjectBackends, Grants: w.authz, TestTimeout: 10 * time.Second, ForgetTimeout: 5 * time.Second,
		HealthWriteTimeout: 5 * time.Second, TestsPerMinute: 1,
		Policy:   netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
		Resolver: r,
	})
	c, err := w.conns.Create(context.Background(), w.tenantA, fleet.ConnectionCreate{
		ProjectID: w.a1, Name: "named", Plugin: "example",
		Settings: map[string]string{"api_url": "https://backend.example.test"},
		Secrets:  fleet.Secrets{"token": exampleToken},
	})
	require.NoError(t, err)
	_, _ = admin.TestSavedConnection(context.Background(), w.tenantA, w.a1, c.ID)

	// Act
	_, err = admin.TestSavedConnection(context.Background(), w.tenantA, w.a1, c.ID)

	// Assert
	assert.Equal(t, []any{true, int32(1)}, []any{errors.Is(err, fleet.ErrConnectionTestLimit), r.n.Load()}, err)
}

// A request that ends during the lookup writes no health: the write runs
// under the context of the request.
func TestSavedConnectionTest_should_write_no_health_when_the_request_ends_during_the_lookup(t *testing.T) {
	// Arrange
	w := newLookupWorld(t, hangingResolver{}, 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	// Act
	_, err := w.admin.TestSavedConnection(ctx, w.tenantA, w.a1, w.id)

	// Assert
	assert.Equal(t, "", w.health(t), err)
}
