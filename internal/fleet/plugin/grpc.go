package plugin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

func statusToProto(s fleet.Status) fleetpb.AllocationStatus {
	switch s {
	case fleet.StatusPending:
		return fleetpb.AllocationStatus_ALLOCATION_STATUS_PENDING
	case fleet.StatusAllocating:
		return fleetpb.AllocationStatus_ALLOCATION_STATUS_ALLOCATING
	case fleet.StatusReady:
		return fleetpb.AllocationStatus_ALLOCATION_STATUS_READY
	case fleet.StatusAllocated:
		return fleetpb.AllocationStatus_ALLOCATION_STATUS_ALLOCATED
	case fleet.StatusDraining:
		return fleetpb.AllocationStatus_ALLOCATION_STATUS_DRAINING
	case fleet.StatusShutdown:
		return fleetpb.AllocationStatus_ALLOCATION_STATUS_SHUTDOWN
	case fleet.StatusFailed:
		return fleetpb.AllocationStatus_ALLOCATION_STATUS_FAILED
	default:
		return fleetpb.AllocationStatus_ALLOCATION_STATUS_UNSPECIFIED
	}
}

func statusFromProto(s fleetpb.AllocationStatus) fleet.Status {
	switch s {
	case fleetpb.AllocationStatus_ALLOCATION_STATUS_PENDING:
		return fleet.StatusPending
	case fleetpb.AllocationStatus_ALLOCATION_STATUS_ALLOCATING:
		return fleet.StatusAllocating
	case fleetpb.AllocationStatus_ALLOCATION_STATUS_READY:
		return fleet.StatusReady
	case fleetpb.AllocationStatus_ALLOCATION_STATUS_ALLOCATED:
		return fleet.StatusAllocated
	case fleetpb.AllocationStatus_ALLOCATION_STATUS_DRAINING:
		return fleet.StatusDraining
	case fleetpb.AllocationStatus_ALLOCATION_STATUS_SHUTDOWN:
		return fleet.StatusShutdown
	case fleetpb.AllocationStatus_ALLOCATION_STATUS_FAILED:
		return fleet.StatusFailed
	default:
		// Treat UNSPECIFIED / unknown as a terminal failure so a misbehaving
		// plugin cannot stall the manager.
		return fleet.StatusFailed
	}
}

func reqToProto(r fleet.AllocationRequest) *fleetpb.AllocationRequest {
	// Anything outside int32 would wrap on the proto field: send 0, so a
	// config bug does not become an over-allocation.
	var capacity int32
	if r.Capacity >= 0 && r.Capacity <= math.MaxInt32 {
		capacity = int32(r.Capacity)
	}
	return &fleetpb.AllocationRequest{
		TenantId:  r.TenantID,
		ProjectId: r.ProjectID,
		FleetId:   r.FleetID,
		Backend:   r.Backend,
		Config:    r.Config,
		Region:    r.Region,
		GameMode:  r.GameMode,
		Capacity:  capacity,
		Labels:    r.Labels,
	}
}

func reqFromProto(p *fleetpb.AllocationRequest) fleet.AllocationRequest {
	if p == nil {
		return fleet.AllocationRequest{}
	}
	return fleet.AllocationRequest{
		TenantID:  p.GetTenantId(),
		ProjectID: p.GetProjectId(),
		FleetID:   p.GetFleetId(),
		Backend:   p.GetBackend(),
		Config:    p.GetConfig(),
		Region:    p.GetRegion(),
		GameMode:  p.GetGameMode(),
		Capacity:  int(p.GetCapacity()),
		Labels:    p.GetLabels(),
	}
}

func allocToProto(a *fleet.Allocation) *fleetpb.Allocation {
	if a == nil {
		return nil
	}
	return &fleetpb.Allocation{
		Id:         int64(a.ID),
		TenantId:   a.TenantID,
		ProjectId:  a.ProjectID,
		FleetId:    a.FleetID,
		Backend:    a.Backend,
		BackendRef: a.BackendRef,
		Region:     a.Region,
		Address:    a.Address,
		Protocol:   a.Protocol,
		Status:     statusToProto(a.Status),
		Metadata:   a.Metadata,
	}
}

func allocFromProto(p *fleetpb.Allocation) *fleet.Allocation {
	if p == nil {
		return nil
	}
	return &fleet.Allocation{
		ID:         fleet.AllocationID(p.GetId()),
		TenantID:   p.GetTenantId(),
		ProjectID:  p.GetProjectId(),
		FleetID:    p.GetFleetId(),
		Backend:    p.GetBackend(),
		BackendRef: p.GetBackendRef(),
		Region:     p.GetRegion(),
		Address:    p.GetAddress(),
		Protocol:   p.GetProtocol(),
		Status:     statusFromProto(p.GetStatus()),
		Metadata:   p.GetMetadata(),
	}
}

// errToStatus / errFromStatus tunnel sentinel errors through gRPC status
// codes so the manager can re-queue (NotFound), wait (ResourceExhausted) or
// fall back (Unimplemented) without string-matching the message.

func errToStatus(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, fleet.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, fleet.ErrUnsupported):
		return status.Error(codes.Unimplemented, err.Error())
	case errors.Is(err, fleet.ErrCapacity):
		return status.Error(codes.ResourceExhausted, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

// errFromStatus maps a status back to a host error. Canceled and
// DeadlineExceeded become the context error only when the caller's own ctx is
// done: a plugin must not choose when the host sees a context error.
func errFromStatus(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	s, ok := status.FromError(err)
	if !ok {
		return err
	}
	switch s.Code() {
	case codes.OK:
		return nil
	case codes.NotFound:
		return fleet.ErrNotFound
	case codes.Unimplemented:
		return fleet.ErrUnsupported
	case codes.ResourceExhausted:
		return fmt.Errorf("%w: %s", fleet.ErrCapacity, s.Message())
	case codes.Canceled, codes.DeadlineExceeded:
		if ctxErr := callerErr(ctx); ctxErr != nil {
			return fmt.Errorf("%w: %s", ctxErr, s.Message())
		}
		return errors.New(s.Message())
	default:
		return errors.New(s.Message())
	}
}

// callerErr returns the error of the caller context, or nil while it is
// live. gRPC ends a call at the context deadline with its own timer, which
// can fire before the timer of the context, so a passed deadline counts as
// done even while ctx.Err is still nil.
func callerErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok && !time.Now().Before(d) {
		return context.DeadlineExceeded
	}
	return nil
}

// grpcServer runs inside the plugin subprocess and forwards inbound RPCs to a
// real fleet.Backend.

type grpcServer struct {
	fleetpb.UnimplementedFleetBackendServer
	impl fleet.Backend
}

func newGRPCServer(impl fleet.Backend) *grpcServer {
	return &grpcServer{impl: impl}
}

func (s *grpcServer) Name(_ context.Context, _ *fleetpb.NameRequest) (*fleetpb.NameResponse, error) {
	return &fleetpb.NameResponse{Name: s.impl.Name()}, nil
}

func (s *grpcServer) Allocate(ctx context.Context, req *fleetpb.AllocateRequest) (*fleetpb.AllocateResponse, error) {
	a, err := s.impl.Allocate(ctx, nil, reqFromProto(req.GetRequest()))
	if err != nil {
		return nil, errToStatus(err)
	}
	return &fleetpb.AllocateResponse{Allocation: allocToProto(a)}, nil
}

func (s *grpcServer) Deallocate(ctx context.Context, req *fleetpb.DeallocateRequest) (*fleetpb.DeallocateResponse, error) {
	if err := s.impl.Deallocate(ctx, nil, fleet.AllocationID(req.GetAllocationId()), req.GetBackendRef()); err != nil {
		return nil, errToStatus(err)
	}
	return &fleetpb.DeallocateResponse{}, nil
}

func (s *grpcServer) Status(ctx context.Context, req *fleetpb.StatusRequest) (*fleetpb.StatusResponse, error) {
	st, err := s.impl.Status(ctx, nil, fleet.AllocationID(req.GetAllocationId()), req.GetBackendRef())
	if err != nil {
		return nil, errToStatus(err)
	}
	return &fleetpb.StatusResponse{Status: statusToProto(st)}, nil
}

func (s *grpcServer) Watch(req *fleetpb.WatchRequest, stream fleetpb.FleetBackend_WatchServer) error {
	ch, err := s.impl.Watch(stream.Context(), nil, fleet.AllocationID(req.GetAllocationId()), req.GetBackendRef())
	if err != nil {
		return errToStatus(err)
	}
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case upd, ok := <-ch:
			if !ok {
				return nil
			}
			msg := &fleetpb.StatusUpdate{
				Status:  statusToProto(upd.Status),
				Address: upd.Address,
			}
			if upd.Err != nil {
				msg.ErrorMessage = upd.Err.Error()
			}
			if err := stream.Send(msg); err != nil {
				return err
			}
		}
	}
}

func (s *grpcServer) HealthCheck(ctx context.Context, _ *fleetpb.HealthCheckRequest) (*fleetpb.HealthCheckResponse, error) {
	if err := s.impl.HealthCheck(ctx, nil); err != nil {
		return nil, errToStatus(err)
	}
	return &fleetpb.HealthCheckResponse{}, nil
}

func (s *grpcServer) Ping(ctx context.Context, _ *fleetpb.PingRequest) (*fleetpb.PingResponse, error) {
	if p, ok := s.impl.(pinger); ok {
		if err := p.Ping(ctx); err != nil {
			return nil, errToStatus(err)
		}
	}
	return &fleetpb.PingResponse{}, nil
}

// grpcClient implements fleet.Backend on the host side. Name is cached after
// the first call so the manager doesn't pay a round-trip every touch.
type grpcClient struct {
	client     fleetpb.FleetBackendClient
	ctx        context.Context // plugin lifetime; per-call deadlines come from the method ctx
	nameMu     sync.Mutex
	cachedName string
}

func newGRPCClient(ctx context.Context, c fleetpb.FleetBackendClient) *grpcClient {
	return &grpcClient{client: c, ctx: ctx}
}

func (c *grpcClient) Name() string {
	c.nameMu.Lock()
	defer c.nameMu.Unlock()
	if c.cachedName != "" {
		return c.cachedName
	}
	resp, err := c.client.Name(c.ctx, &fleetpb.NameRequest{})
	if err != nil {
		return "plugin"
	}
	c.cachedName = resp.GetName()
	return c.cachedName
}

// noConnection refuses a call with a project connection before any request
// is built: a version 1 plugin ignores the connection and would serve the
// call from its platform cluster.
func noConnection(conn *fleet.Connection) error {
	if conn != nil {
		return fleet.ErrPluginTooOld
	}
	return nil
}

func (c *grpcClient) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	if err := noConnection(conn); err != nil {
		return nil, err
	}
	resp, err := c.client.Allocate(ctx, &fleetpb.AllocateRequest{Request: reqToProto(req)})
	if err != nil {
		return nil, errFromStatus(ctx, err)
	}
	if resp.GetAllocation() == nil {
		return nil, errors.New("fleet plugin: the answer has no allocation")
	}
	return allocFromProto(resp.GetAllocation()), nil
}

func (c *grpcClient) Deallocate(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, backendRef string) error {
	if err := noConnection(conn); err != nil {
		return err
	}
	_, err := c.client.Deallocate(ctx, &fleetpb.DeallocateRequest{AllocationId: int64(id), BackendRef: backendRef})
	return errFromStatus(ctx, err)
}

func (c *grpcClient) Status(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, backendRef string) (fleet.Status, error) {
	if err := noConnection(conn); err != nil {
		return fleet.StatusFailed, err
	}
	resp, err := c.client.Status(ctx, &fleetpb.StatusRequest{AllocationId: int64(id), BackendRef: backendRef})
	if err != nil {
		return fleet.StatusFailed, errFromStatus(ctx, err)
	}
	// An unknown state must not read as the end of the server: the cleanup job
	// stops a server that has ended.
	if status := resp.GetStatus(); statusToProto(statusFromProto(status)) != status {
		return fleet.StatusFailed, fmt.Errorf("fleet plugin: unknown status %v", status)
	}
	return statusFromProto(resp.GetStatus()), nil
}

func (c *grpcClient) Watch(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, backendRef string) (<-chan fleet.StatusUpdate, error) {
	if err := noConnection(conn); err != nil {
		return nil, err
	}
	// Derive a cancellable child ctx so the gRPC stream is torn down as
	// soon as the goroutine exits — whether the caller cancelled, the
	// stream closed, or we returned because the caller stopped reading.
	streamCtx, cancel := context.WithCancel(ctx)
	stream, err := c.client.Watch(streamCtx, &fleetpb.WatchRequest{AllocationId: int64(id), BackendRef: backendRef})
	if err != nil {
		cancel()
		return nil, errFromStatus(ctx, err)
	}
	out := make(chan fleet.StatusUpdate, 1)
	go func() {
		defer cancel()
		defer close(out)
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			upd := fleet.StatusUpdate{
				Status:  statusFromProto(msg.GetStatus()),
				Address: msg.GetAddress(),
			}
			if m := msg.GetErrorMessage(); m != "" {
				upd.Err = errors.New(m)
			}
			select {
			case <-ctx.Done():
				return
			case out <- upd:
			}
		}
	}()
	return out, nil
}

func (c *grpcClient) HealthCheck(ctx context.Context, conn *fleet.Connection) error {
	if err := noConnection(conn); err != nil {
		return err
	}
	_, err := c.client.HealthCheck(ctx, &fleetpb.HealthCheckRequest{})
	return errFromStatus(ctx, err)
}

// Ping is the host's plugin-liveness probe; not part of fleet.Backend.
func (c *grpcClient) Ping(ctx context.Context) error {
	_, err := c.client.Ping(ctx, &fleetpb.PingRequest{})
	return errFromStatus(ctx, err)
}

func (s *grpcServer) CleanupResolution(ctx context.Context, req *fleetpb.CleanupResolutionRequest) (*fleetpb.CleanupResolutionResponse, error) {
	cleaner, ok := s.impl.(fleet.ResolutionCleaner)
	if !ok {
		return nil, errToStatus(fleet.ErrUnsupported)
	}
	if err := cleaner.CleanupResolution(ctx, nil, req.GetProjectId(), req.GetResolutionId(), req.GetConfig()); err != nil {
		return nil, errToStatus(err)
	}
	return &fleetpb.CleanupResolutionResponse{}, nil
}

func (c *grpcClient) CleanupResolution(ctx context.Context, conn *fleet.Connection, projectID int64, id string, config map[string]string) error {
	if err := noConnection(conn); err != nil {
		return err
	}
	_, err := c.client.CleanupResolution(ctx, &fleetpb.CleanupResolutionRequest{ResolutionId: id, Config: config, ProjectId: projectID})
	return errFromStatus(ctx, err)
}

func (s *grpcServer) ListServers(ctx context.Context, _ *fleetpb.ListServersRequest) (*fleetpb.ListServersResponse, error) {
	lister, ok := s.impl.(fleet.ServerLister)
	if !ok {
		return nil, errToStatus(fleet.ErrUnsupported)
	}
	servers, err := lister.ListServers(ctx, nil)
	if err != nil {
		return nil, errToStatus(err)
	}
	resp := &fleetpb.ListServersResponse{Servers: make([]*fleetpb.RunningServer, 0, len(servers))}
	for _, server := range servers {
		resp.Servers = append(resp.Servers, &fleetpb.RunningServer{
			BackendRef: server.BackendRef, Label: server.Label, Status: statusToProto(server.Status),
		})
	}
	return resp, nil
}

func (c *grpcClient) ListServers(ctx context.Context, conn *fleet.Connection) ([]fleet.RunningServer, error) {
	if err := noConnection(conn); err != nil {
		return nil, err
	}
	resp, err := c.client.ListServers(ctx, &fleetpb.ListServersRequest{})
	if err != nil {
		return nil, errFromStatus(ctx, err)
	}
	servers := make([]fleet.RunningServer, 0, len(resp.GetServers()))
	for _, server := range resp.GetServers() {
		servers = append(servers, fleet.RunningServer{
			BackendRef: server.GetBackendRef(), Label: server.GetLabel(), Status: statusFromProto(server.GetStatus()),
		})
	}
	return servers, nil
}
