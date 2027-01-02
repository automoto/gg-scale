package plugin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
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

// ── translation tables ──────────────────────────────────────────────────────

func TestStatusRoundTrip(t *testing.T) {
	all := []fleet.Status{
		fleet.StatusPending,
		fleet.StatusAllocating,
		fleet.StatusReady,
		fleet.StatusAllocated,
		fleet.StatusDraining,
		fleet.StatusShutdown,
		fleet.StatusFailed,
	}
	for _, s := range all {
		t.Run(s.String(), func(t *testing.T) {
			got := statusFromProto(statusToProto(s))

			assert.Equal(t, s, got)
		})
	}
}

func TestStatusFromProtoUnspecifiedReturnsFailed(t *testing.T) {
	got := statusFromProto(fleetpb.AllocationStatus_ALLOCATION_STATUS_UNSPECIFIED)

	assert.Equal(t, fleet.StatusFailed, got)
}

func TestReqToProtoPropagatesAllFields(t *testing.T) {
	in := fleet.AllocationRequest{
		TenantID:  7,
		ProjectID: 11,
		Region:    "us-east-1",
		GameMode:  "ranked",
		Capacity:  4,
		Labels:    map[string]string{"map": "tundra"},
	}

	got := reqToProto(in)

	assert.Equal(t, int64(7), got.GetTenantId())
	assert.Equal(t, int64(11), got.GetProjectId())
	assert.Equal(t, "us-east-1", got.GetRegion())
	assert.Equal(t, "ranked", got.GetGameMode())
	assert.Equal(t, int32(4), got.GetCapacity())
	assert.Equal(t, "tundra", got.GetLabels()["map"])
}

func TestReqToProtoClampsOverflowCapacityToZero(t *testing.T) {
	in := fleet.AllocationRequest{Capacity: math.MaxInt32 + 1}

	got := reqToProto(in)

	assert.Equal(t, int32(0), got.GetCapacity())
}

func TestReqToProtoClampsNegativeCapacityToZero(t *testing.T) {
	in := fleet.AllocationRequest{Capacity: -5}

	got := reqToProto(in)

	assert.Equal(t, int32(0), got.GetCapacity())
}

func TestAllocRoundTripPreservesFields(t *testing.T) {
	in := &fleet.Allocation{
		ID: 42, TenantID: 1, ProjectID: 2,
		Backend: "ovh", BackendRef: "instance-xyz",
		Region: "eu-1", Address: "10.0.0.5:7777", Protocol: "udp",
		Status:   fleet.StatusReady,
		Metadata: map[string]string{"flavor": "eco"},
	}

	got := allocFromProto(allocToProto(in))

	assert.Equal(t, in, got)
}

func TestErrToStatusMapsSentinels(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{"not_found_maps_back", fleet.ErrNotFound, fleet.ErrNotFound},
		{"unsupported_maps_back", fleet.ErrUnsupported, fleet.ErrUnsupported},
		{"no_free_server_maps_back", fmt.Errorf("limit of the account: %w", fleet.ErrCapacity), fleet.ErrCapacity},
		{"no_platform_default_maps_back", fmt.Errorf("plugin: %w", fleet.ErrNoPlatformDefault), fleet.ErrNoPlatformDefault},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := errFromStatus(context.Background(), errToStatus(tc.err))

			assert.True(t, errors.Is(got, tc.want), "expected %v, got %v", tc.want, got)
		})
	}
}

// "This plugin has no platform cluster" is a failed precondition, not an
// internal error, and a failed precondition without the reason is not it.
func TestErrToStatus_should_send_no_platform_default_as_a_failed_precondition(t *testing.T) {
	s, _ := status.FromError(errToStatus(fleet.ErrNoPlatformDefault))
	other := errFromStatus(context.Background(), status.Error(codes.FailedPrecondition, "other"))

	assert.Equal(t, []any{codes.FailedPrecondition, false}, []any{s.Code(), errors.Is(other, fleet.ErrNoPlatformDefault)})
}

func TestErrFromStatus_should_return_the_context_error_when_the_caller_context_is_done(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	tests := []struct {
		name string
		ctx  context.Context
		code codes.Code
		want error
	}{
		{"should_map_canceled", canceled, codes.Canceled, context.Canceled},
		{"should_map_deadline_exceeded", expired, codes.DeadlineExceeded, context.DeadlineExceeded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := errFromStatus(tc.ctx, status.Error(tc.code, "call ended"))

			assert.ErrorIs(t, got, tc.want)
		})
	}
}

func TestErrFromStatus_should_not_return_a_context_error_when_the_caller_context_is_live(t *testing.T) {
	tests := []struct {
		name string
		code codes.Code
		want error
	}{
		{"should_not_map_canceled", codes.Canceled, context.Canceled},
		{"should_not_map_deadline_exceeded", codes.DeadlineExceeded, context.DeadlineExceeded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := errFromStatus(context.Background(), status.Error(tc.code, "the plugin says so"))

			assert.False(t, errors.Is(got, tc.want), "got %v", got)
		})
	}
}

func TestErrFromStatus_should_keep_the_message_of_a_context_error(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got := errFromStatus(ctx, status.Error(codes.Canceled, "plugin call stopped"))

	assert.ErrorContains(t, got, "plugin call stopped")
}

func TestClient_should_return_a_deadline_error_when_the_call_times_out(t *testing.T) {
	impl := &fakeBackend{allocate: func(fleet.AllocationRequest) (*fleet.Allocation, error) {
		time.Sleep(200 * time.Millisecond)
		return &fleet.Allocation{}, nil
	}}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := c.Allocate(ctx, nil, fleet.AllocationRequest{TenantID: 1})

	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// passedDeadline is a context whose deadline has passed while its own timer
// has not fired yet, so Err is still nil.
type passedDeadline struct{ context.Context }

func (passedDeadline) Deadline() (time.Time, bool) { return time.Now().Add(-time.Millisecond), true }

func TestErrFromStatus_should_return_a_deadline_error_when_the_deadline_passed_before_the_context_timer(t *testing.T) {
	// gRPC ends the call with its own timer for the same deadline, which can
	// fire before the timer of the context.
	err := errFromStatus(passedDeadline{context.Background()}, status.Error(codes.DeadlineExceeded, "context deadline exceeded"))

	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// A plugin can end a call with DeadlineExceeded or Canceled of its own (for
// example a call to its cluster that timed out). While the deadline of the
// caller is far away, that is a plugin error, not a context error of the
// caller.
func TestErrFromStatus_should_not_return_a_context_error_when_the_caller_deadline_has_not_passed(t *testing.T) {
	for _, code := range []codes.Code{codes.DeadlineExceeded, codes.Canceled} {
		t.Run(code.String(), func(t *testing.T) {
			// Arrange
			ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
			defer cancel()

			// Act
			err := errFromStatus(ctx, status.Error(code, "cluster call timed out"))

			// Assert
			assert.Equal(t,
				[]bool{true, false, false},
				[]bool{err != nil, errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled)})
		})
	}
}

func TestErrToStatusNilStaysNil(t *testing.T) {
	assert.NoError(t, errToStatus(nil))
	assert.NoError(t, errFromStatus(context.Background(), nil))
}

func TestErrToStatusGenericPreservesMessage(t *testing.T) {
	got := errFromStatus(context.Background(), errToStatus(errors.New("boom")))

	require.Error(t, got)
	assert.Contains(t, got.Error(), "boom")
}

// ── round-trip through gRPC (bufconn, no subprocess) ────────────────────────
//
// These tests stand up the FleetBackend service on an in-memory listener and
// drive it with the host-side grpcClient. This exercises the full translation
// layer (server + client + streaming) without involving hashicorp/go-plugin's
// subprocess machinery — that gets covered by the integration test against
// the reference plugin binary.

type fakeBackend struct {
	mu sync.Mutex

	name        string
	allocate    func(fleet.AllocationRequest) (*fleet.Allocation, error)
	deallocate  func(fleet.AllocationID, string) error
	statusFn    func() (fleet.Status, error)
	watchFn     func() (<-chan fleet.StatusUpdate, error)
	healthCheck func() error

	deallocCalls []fleet.AllocationID
	nameCalls    int
}

func (f *fakeBackend) Name() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nameCalls++
	return f.name
}

func (f *fakeBackend) Allocate(_ context.Context, _ *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	return f.allocate(req)
}

func (f *fakeBackend) Deallocate(_ context.Context, _ *fleet.Connection, id fleet.AllocationID, ref string) error {
	f.mu.Lock()
	f.deallocCalls = append(f.deallocCalls, id)
	f.mu.Unlock()
	if f.deallocate != nil {
		return f.deallocate(id, ref)
	}
	return nil
}

func (f *fakeBackend) Status(_ context.Context, _ *fleet.Connection, _ fleet.AllocationID, _ string) (fleet.Status, error) {
	return f.statusFn()
}

func (f *fakeBackend) Watch(_ context.Context, _ *fleet.Connection, _ fleet.AllocationID, _ string) (<-chan fleet.StatusUpdate, error) {
	return f.watchFn()
}

func (f *fakeBackend) HealthCheck(_ context.Context, _ *fleet.Connection) error {
	if f.healthCheck == nil {
		return nil
	}
	return f.healthCheck()
}

func dialBufconn(t *testing.T, impl fleet.Backend) (*grpcClient, func()) {
	t.Helper()
	lis := bufconn.Listen(1048576)
	srv := grpc.NewServer()
	fleetpb.RegisterFleetBackendServer(srv, newGRPCServer(impl, ProtocolV2))
	go func() { _ = srv.Serve(lis) }()

	conn, err := grpc.NewClient(
		"passthrough://bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(_ context.Context, _ string) (net.Conn, error) { return lis.Dial() }),
	)
	require.NoError(t, err)

	c := newGRPCClient(context.Background(), fleetpb.NewFleetBackendClient(conn), ProtocolV2)
	cleanup := func() {
		_ = conn.Close()
		srv.Stop()
	}
	return c, cleanup
}

func TestRoundTripAllocate(t *testing.T) {
	wantAlloc := &fleet.Allocation{
		ID: 99, TenantID: 1, ProjectID: 2,
		Backend: "fake", BackendRef: "ref-1",
		Region: "us-east-1", Address: "1.2.3.4:80",
		Status: fleet.StatusReady,
	}
	impl := &fakeBackend{
		allocate: func(req fleet.AllocationRequest) (*fleet.Allocation, error) {
			assert.Equal(t, int64(1), req.TenantID)
			assert.Equal(t, "ranked", req.GameMode)
			return wantAlloc, nil
		},
	}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	got, err := c.Allocate(context.Background(), nil, fleet.AllocationRequest{
		TenantID: 1, GameMode: "ranked", Capacity: 4,
	})

	require.NoError(t, err)
	assert.Equal(t, wantAlloc, got)
}

func TestRoundTripAllocateNotFoundSentinelSurfaces(t *testing.T) {
	impl := &fakeBackend{
		allocate: func(fleet.AllocationRequest) (*fleet.Allocation, error) {
			return nil, fleet.ErrNotFound
		},
	}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	_, err := c.Allocate(context.Background(), nil, fleet.AllocationRequest{})

	require.Error(t, err)
	assert.True(t, errors.Is(err, fleet.ErrNotFound))
}

func TestRoundTripStatus(t *testing.T) {
	impl := &fakeBackend{
		statusFn: func() (fleet.Status, error) { return fleet.StatusAllocated, nil },
	}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	got, err := c.Status(context.Background(), nil, 5, "ref")

	require.NoError(t, err)
	assert.Equal(t, fleet.StatusAllocated, got)
}

func TestRoundTripDeallocateInvokesBackend(t *testing.T) {
	impl := &fakeBackend{}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	err := c.Deallocate(context.Background(), nil, 7, "ref-7")

	require.NoError(t, err)
	assert.Equal(t, []fleet.AllocationID{7}, impl.deallocCalls)
}

func TestRoundTripWatchPipesUpdatesAndClosesOnEOF(t *testing.T) {
	src := make(chan fleet.StatusUpdate, 3)
	src <- fleet.StatusUpdate{Status: fleet.StatusAllocating}
	src <- fleet.StatusUpdate{Status: fleet.StatusReady, Address: "1.2.3.4:80"}
	close(src)

	impl := &fakeBackend{
		watchFn: func() (<-chan fleet.StatusUpdate, error) { return src, nil },
	}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ch, err := c.Watch(ctx, nil, 1, "ref")
	require.NoError(t, err)

	got := drainStatuses(t, ch)
	require.Len(t, got, 2)
	assert.Equal(t, fleet.StatusAllocating, got[0].Status)
	assert.Equal(t, fleet.StatusReady, got[1].Status)
	assert.Equal(t, "1.2.3.4:80", got[1].Address)
}

func TestRoundTripWatchPropagatesErrorMessage(t *testing.T) {
	src := make(chan fleet.StatusUpdate, 1)
	src <- fleet.StatusUpdate{Status: fleet.StatusFailed, Err: errors.New("oom")}
	close(src)

	impl := &fakeBackend{
		watchFn: func() (<-chan fleet.StatusUpdate, error) { return src, nil },
	}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ch, err := c.Watch(ctx, nil, 1, "ref")
	require.NoError(t, err)

	got := drainStatuses(t, ch)
	require.Len(t, got, 1)
	assert.Equal(t, fleet.StatusFailed, got[0].Status)
	require.Error(t, got[0].Err)
	assert.Contains(t, got[0].Err.Error(), "oom")
}

func TestRoundTripHealthCheckSurfacesError(t *testing.T) {
	impl := &fakeBackend{
		healthCheck: func() error { return errors.New("dead") },
	}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	err := c.HealthCheck(context.Background(), nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "dead")
}

func TestRoundTripNameIsCached(t *testing.T) {
	impl := &fakeBackend{name: "fake"}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	first := c.Name()
	second := c.Name()

	assert.Equal(t, "fake", first)
	assert.Equal(t, first, second)
	impl.mu.Lock()
	defer impl.mu.Unlock()
	assert.Equal(t, 1, impl.nameCalls)
}

func TestRoundTripPingReturnsNoError(t *testing.T) {
	c, cleanup := dialBufconn(t, &fakeBackend{})
	defer cleanup()

	err := c.Ping(context.Background())

	assert.NoError(t, err)
}

func drainStatuses(t *testing.T, ch <-chan fleet.StatusUpdate) []fleet.StatusUpdate {
	t.Helper()
	var out []fleet.StatusUpdate
	timeout := time.After(2 * time.Second)
	for {
		select {
		case upd, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, upd)
		case <-timeout:
			t.Fatalf("watch channel did not close in time; collected %d updates", len(out))
		}
	}
}

type resolutionBackend struct {
	fakeBackend
	cleaned string
}

func (b *resolutionBackend) CleanupResolution(_ context.Context, _ *fleet.Connection, _ int64, id string, _ map[string]string) error {
	b.cleaned = id
	return nil
}

func TestRoundTripResolutionCleanup(t *testing.T) {
	backend := &resolutionBackend{}
	client, cleanup := dialBufconn(t, backend)
	defer cleanup()
	err := client.CleanupResolution(context.Background(), nil, 2, "mm_recovery", map[string]string{"namespace": "games"})
	assert.NoError(t, err)
	assert.Equal(t, "mm_recovery", backend.cleaned)
}
