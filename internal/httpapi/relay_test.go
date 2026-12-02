package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/relaynode"
)

func humaStatus(t *testing.T, err error) int {
	t.Helper()
	require.Error(t, err)
	se, ok := err.(huma.StatusError)
	require.True(t, ok, "error is not a huma.StatusError: %v", err)
	return se.GetStatus()
}

func TestVerifyRelayMatchMembership(t *testing.T) {
	q := matchmaker.NewMemQueue()
	tctx := db.WithTenant(context.Background(), 1)
	require.NoError(t, q.CreateMatch(tctx, &matchmaker.Match{
		ID:        "mm_room",
		TenantID:  1,
		ProjectID: 7,
		Roster:    []matchmaker.RosterEntry{{PlayerID: 41}, {PlayerID: 42}},
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}))
	d := Deps{Matchmaker: q}

	t.Run("member is allowed", func(t *testing.T) {
		assert.NoError(t, verifyRelayMatchMembership(tctx, d, 7, 42, "mm_room"))
	})
	t.Run("non-member is forbidden", func(t *testing.T) {
		assert.Equal(t, 403, humaStatus(t, verifyRelayMatchMembership(tctx, d, 7, 99, "mm_room")))
	})
	t.Run("cross-project match is forbidden", func(t *testing.T) {
		assert.Equal(t, 403, humaStatus(t, verifyRelayMatchMembership(tctx, d, 8, 41, "mm_room")))
	})
	t.Run("unknown match is forbidden, not enumerable", func(t *testing.T) {
		assert.Equal(t, 403, humaStatus(t, verifyRelayMatchMembership(tctx, d, 7, 41, "mm_missing")))
	})
	t.Run("no matchmaker configured", func(t *testing.T) {
		assert.Equal(t, 400, humaStatus(t, verifyRelayMatchMembership(tctx, Deps{}, 7, 41, "mm_room")))
	})
}

type stubRelayNodes struct {
	sel relaynode.Selection
	err error
}

func (s stubRelayNodes) Select(context.Context, string, string) (relaynode.Selection, error) {
	return s.sel, s.err
}

// recordingRelayNodes keeps the region and key of its last Select.
type recordingRelayNodes struct{ region, key string }

func (r *recordingRelayNodes) Select(_ context.Context, region, key string) (relaynode.Selection, error) {
	r.region, r.key = region, key
	return relaynode.Selection{URLs: []string{"turn:a:3478"}}, nil
}

func selectForRequest(t *testing.T, relayRegion string, in relayCredentialsInput) *recordingRelayNodes {
	t.Helper()
	rec := &recordingRelayNodes{}
	d := Deps{RelayNodes: rec, RelayRegion: relayRegion}

	_, err := selectRelayNodesFor(t.Context(), d, &in, 1, 42)

	require.NoError(t, err)
	return rec
}

func TestRelayCredentials_should_key_by_match_when_match_id_is_set(t *testing.T) {
	rec := selectForRequest(t, "", relayCredentialsInput{MatchID: "mm_1"})

	assert.Equal(t, "m:mm_1", rec.key)
}

func TestRelayCredentials_should_key_by_player_without_a_match(t *testing.T) {
	rec := selectForRequest(t, "", relayCredentialsInput{})

	assert.Equal(t, "p:1:42", rec.key)
}

func TestRelayCredentials_should_use_the_server_region_when_none_is_given(t *testing.T) {
	rec := selectForRequest(t, "us-east", relayCredentialsInput{})

	assert.Equal(t, "us-east", rec.region)
}

func TestRelayCredentials_should_prefer_the_requested_region(t *testing.T) {
	rec := selectForRequest(t, "us-east", relayCredentialsInput{Region: "eu-west"})

	assert.Equal(t, "eu-west", rec.region)
}

func TestSelectRelayNodes_should_return_503_without_a_selector(t *testing.T) {
	_, err := selectRelayNodes(t.Context(), Deps{}, "us-east", "k")

	assert.Equal(t, http.StatusServiceUnavailable, wrappedHumaStatus(t, err))
}

func TestSelectRelayNodes_should_return_503_when_no_node_is_eligible(t *testing.T) {
	d := Deps{RelayNodes: stubRelayNodes{err: relaynode.ErrNoEligibleNodes}}

	_, err := selectRelayNodes(t.Context(), d, "us-east", "k")

	assert.Equal(t, http.StatusServiceUnavailable, wrappedHumaStatus(t, err))
}

// wrappedHumaStatus reads the status of a huma error that may be wrapped,
// for example by huma.ErrorWithHeaders.
func wrappedHumaStatus(t *testing.T, err error) int {
	t.Helper()
	var se huma.StatusError
	require.ErrorAs(t, err, &se)
	return se.GetStatus()
}

func TestSelectRelayNodes_should_set_retry_after_on_503(t *testing.T) {
	d := Deps{RelayNodes: stubRelayNodes{err: relaynode.ErrNoEligibleNodes}}

	_, err := selectRelayNodes(t.Context(), d, "us-east", "k")

	var he huma.HeadersError
	require.ErrorAs(t, err, &he)
	assert.Equal(t, "10", he.GetHeaders().Get("Retry-After"))
}

func TestSelectRelayNodes_should_count_a_refusal_in_the_metric(t *testing.T) {
	reg := prometheus.NewRegistry()
	metrics := observability.NewMetrics(reg)
	d := Deps{RelayNodes: stubRelayNodes{err: relaynode.ErrNoEligibleNodes}, Metrics: metrics}

	_, _ = selectRelayNodes(t.Context(), d, "us-east", "k")

	assert.InDelta(t, 1, counterValue(t, reg, "ggscale_relay_no_eligible_nodes_total"), 0)
}

func counterValue(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == name {
			return f.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s not registered", name)
	return 0
}

func TestSelectRelayNodes_should_return_500_on_a_store_error(t *testing.T) {
	d := Deps{RelayNodes: stubRelayNodes{err: errors.New("db down")}}

	_, err := selectRelayNodes(t.Context(), d, "us-east", "k")

	assert.Equal(t, http.StatusInternalServerError, humaStatus(t, err))
}

func TestSelectRelayNodes_should_return_the_selection(t *testing.T) {
	want := relaynode.Selection{URLs: []string{"turn:a:3478"}, Region: "us-east"}
	d := Deps{RelayNodes: stubRelayNodes{sel: want}}

	got, err := selectRelayNodes(t.Context(), d, "us-east", "k")

	require.NoError(t, err)
	assert.Equal(t, want, got)
}

type denyLimiter struct{ retryAfter time.Duration }

func (l denyLimiter) Allow(context.Context, string, float64, float64) (ratelimit.Decision, error) {
	return ratelimit.Decision{RetryAfter: l.retryAfter}, nil
}

func throttledRelayCredentials(t *testing.T) error {
	t.Helper()
	auth, err := rbac.NewMemoryAuthorizer()
	require.NoError(t, err)
	auth.OverrideFeatureForTest(rbac.FeatureP2PRelay, true)
	d := Deps{RBAC: auth, Limiter: denyLimiter{retryAfter: 4500 * time.Millisecond}}
	ctx := playerauth.WithID(db.WithProject(db.WithTenant(t.Context(), 1), 7), 42)
	_, err = relayCredentials(d)(ctx, &relayCredentialsInput{})
	return err
}

func TestRelayCredentials_should_return_429_when_throttled(t *testing.T) {
	err := throttledRelayCredentials(t)

	assert.Equal(t, http.StatusTooManyRequests, wrappedHumaStatus(t, err))
}

func TestRelayCredentials_should_set_retry_after_when_throttled(t *testing.T) {
	err := throttledRelayCredentials(t)

	var he huma.HeadersError
	require.ErrorAs(t, err, &he)
	assert.Equal(t, "5", he.GetHeaders().Get("Retry-After"))
}

func TestRelayCredentials_should_still_rate_limit_a_move(t *testing.T) {
	auth, err := rbac.NewMemoryAuthorizer()
	require.NoError(t, err)
	auth.OverrideFeatureForTest(rbac.FeatureP2PRelay, true)
	m := &fakeRelayMeter{}
	checker := &countingMoveChecker{}
	d := Deps{RBAC: auth, Limiter: denyLimiter{retryAfter: time.Second}, RelayMeter: m, RelayMoveChecker: checker}
	ctx := playerauth.WithID(db.WithProject(db.WithTenant(t.Context(), 1), 7), 42)

	_, err = relayCredentials(d)(ctx, &relayCredentialsInput{MoveFrom: "turn:old:3478"})

	assert.Equal(t, http.StatusTooManyRequests, wrappedHumaStatus(t, err))
	assert.Equal(t, []int{0, 0, 0}, []int{checker.calls, m.allowCalls, m.capCalls})
}

type countingMoveChecker struct{ calls int }

func (c *countingMoveChecker) Draining(context.Context, string) (bool, error) {
	c.calls++
	return true, nil
}

type fakeRelayMeter struct {
	allowErr             error
	allowCalls, capCalls int
}

func (f *fakeRelayMeter) Allow(context.Context, int64) (*int64, error) {
	f.allowCalls++
	return nil, f.allowErr
}

func (f *fakeRelayMeter) Cap(context.Context, int64) (*int64, error) {
	f.capCalls++
	return nil, nil
}

type fakeMoveChecker struct{ draining bool }

func (f fakeMoveChecker) Draining(context.Context, string) (bool, error) { return f.draining, nil }

func TestRelayCredentials_should_not_count_a_move_from_a_draining_relay(t *testing.T) {
	m := &fakeRelayMeter{}
	d := Deps{RelayMeter: m, RelayMoveChecker: fakeMoveChecker{draining: true}}

	_, err := meterRelayIssue(t.Context(), d, &relayCredentialsInput{MoveFrom: "turn:old:3478"}, 1)

	require.NoError(t, err)
	assert.Equal(t, []int{0, 1}, []int{m.allowCalls, m.capCalls})
}

func TestRelayCredentials_should_count_a_move_from_an_active_relay(t *testing.T) {
	m := &fakeRelayMeter{}
	d := Deps{RelayMeter: m, RelayMoveChecker: fakeMoveChecker{draining: false}}

	_, err := meterRelayIssue(t.Context(), d, &relayCredentialsInput{MoveFrom: "turn:old:3478"}, 1)

	require.NoError(t, err)
	assert.Equal(t, []int{1, 0}, []int{m.allowCalls, m.capCalls})
}

func TestRelayCredentials_should_count_a_request_without_move_from(t *testing.T) {
	m := &fakeRelayMeter{}
	d := Deps{RelayMeter: m, RelayMoveChecker: fakeMoveChecker{draining: true}}

	_, err := meterRelayIssue(t.Context(), d, &relayCredentialsInput{}, 1)

	require.NoError(t, err)
	assert.Equal(t, []int{1, 0}, []int{m.allowCalls, m.capCalls})
}

func TestRelayCredentials_should_issue_a_move_for_a_tenant_at_its_cap(t *testing.T) {
	m := &fakeRelayMeter{allowErr: &quota.ErrQuotaExceeded{Axis: quota.AxisRelaySessions}}
	d := Deps{RelayMeter: m, RelayMoveChecker: fakeMoveChecker{draining: true}}

	_, err := meterRelayIssue(t.Context(), d, &relayCredentialsInput{MoveFrom: "turn:old:3478"}, 1)

	assert.NoError(t, err)
}

func TestRelayCredentials_should_refuse_a_new_session_at_the_cap(t *testing.T) {
	m := &fakeRelayMeter{allowErr: &quota.ErrQuotaExceeded{Axis: quota.AxisRelaySessions}}

	_, err := meterRelayIssue(t.Context(), Deps{RelayMeter: m}, &relayCredentialsInput{}, 1)

	assert.Equal(t, http.StatusForbidden, humaStatus(t, err))
}
