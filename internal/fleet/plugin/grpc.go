package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"slices"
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
	var ce *fleet.ConnectionError
	if errors.As(err, &ce) {
		return connErrToStatus(ce, err.Error())
	}
	switch {
	case errors.Is(err, fleet.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, fleet.ErrUnsupported):
		return status.Error(codes.Unimplemented, err.Error())
	case errors.Is(err, fleet.ErrCapacity):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, fleet.ErrNoPlatformDefault):
		st := status.New(codes.FailedPrecondition, err.Error())
		if detailed, derr := st.WithDetails(&fleetpb.ErrorReason{Reason: reasonNoPlatformDefault}); derr == nil {
			st = detailed
		}
		return st.Err()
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
	case codes.FailedPrecondition:
		if reasonOf(s) == reasonNoPlatformDefault {
			return fleet.ErrNoPlatformDefault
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

// connToProto builds the connection field of a request. It copies the maps,
// and it sets the address allow-list of the host, not the one of conn.
func connToProto(conn *fleet.Connection, allowedCIDRs []string, allowedPorts []uint16) *fleetpb.Connection {
	ports := make([]uint32, 0, len(allowedPorts))
	for _, p := range allowedPorts {
		ports = append(ports, uint32(p))
	}
	return &fleetpb.Connection{
		Id:           conn.ID,
		Version:      conn.Version,
		TenantId:     conn.TenantID,
		ProjectId:    conn.ProjectID,
		Settings:     maps.Clone(conn.Settings),
		Secrets:      maps.Clone(map[string]string(conn.Secrets)),
		AllowedCidrs: slices.Clone(allowedCIDRs),
		AllowedPorts: ports,
	}
}

func connFromProto(p *fleetpb.Connection) *fleet.Connection {
	var ports []uint16
	for _, port := range p.GetAllowedPorts() {
		if port >= 1 && port <= math.MaxUint16 {
			ports = append(ports, uint16(port))
		}
	}
	return &fleet.Connection{
		ID:           p.GetId(),
		Version:      p.GetVersion(),
		TenantID:     p.GetTenantId(),
		ProjectID:    p.GetProjectId(),
		Settings:     p.GetSettings(),
		Secrets:      fleet.Secrets(p.GetSecrets()),
		AllowedCIDRs: p.GetAllowedCidrs(),
		AllowedPorts: ports,
	}
}

// grpcServer runs inside the plugin subprocess and forwards inbound RPCs to a
// real fleet.Backend. version is the negotiated protocol version.

type grpcServer struct {
	fleetpb.UnimplementedFleetBackendServer
	impl    fleet.Backend
	version int
}

func newGRPCServer(impl fleet.Backend, version int) *grpcServer {
	return &grpcServer{impl: impl, version: version}
}

// ErrConnectionOfOtherProject is a call whose connection is not of the tenant
// and project of the request. The host refuses it before it sends anything,
// so the secrets of the connection do not leave the host.
var ErrConnectionOfOtherProject = errors.New("fleet plugin: the connection is not of the tenant and project of the request")

// errOtherProject refuses a connection that is not of the tenant and project
// of the request. The host checks this first, in Allocate (tenant and
// project) and CleanupResolution (project); the plugin checks it again.
var errOtherProject = status.Error(codes.FailedPrecondition, "fleet plugin: the connection is not of the project of the request")

// connection reads the connection of a request. It refuses a connection at
// protocol version 1 (the host never sends one) and a connection for a
// backend that cannot serve one: such a call must never reach the platform
// cluster.
func (s *grpcServer) connection(p *fleetpb.Connection) (*fleet.Connection, error) {
	if p == nil {
		return nil, nil
	}
	if s.version < ProtocolV2 {
		return nil, status.Error(codes.FailedPrecondition, "fleet plugin: a connection at plugin protocol version 1")
	}
	cb, ok := s.impl.(fleet.ConnectionBackend)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "fleet plugin: this backend does not serve a project connection")
	}
	if _, missing := fleet.MissingRequiredSecret(cb.Fields(), p.GetSecrets()); missing {
		return nil, connErrToStatus(fleet.ErrConnectionSecretMissing, ErrMissingSecret.Error())
	}
	return connFromProto(p), nil
}

func (s *grpcServer) Name(_ context.Context, _ *fleetpb.NameRequest) (*fleetpb.NameResponse, error) {
	return &fleetpb.NameResponse{Name: s.impl.Name()}, nil
}

func (s *grpcServer) Allocate(ctx context.Context, req *fleetpb.AllocateRequest) (*fleetpb.AllocateResponse, error) {
	conn, err := s.connection(req.GetConnection())
	if err != nil {
		return nil, err
	}
	r := reqFromProto(req.GetRequest())
	if conn != nil && (conn.TenantID != r.TenantID || conn.ProjectID != r.ProjectID) {
		return nil, errOtherProject
	}
	a, err := s.impl.Allocate(ctx, conn, r)
	if err != nil {
		return nil, statusWithEcho(errToStatus(err), conn)
	}
	return &fleetpb.AllocateResponse{Allocation: allocToProto(a), Echo: echoOf(conn)}, nil
}

func (s *grpcServer) Deallocate(ctx context.Context, req *fleetpb.DeallocateRequest) (*fleetpb.DeallocateResponse, error) {
	conn, err := s.connection(req.GetConnection())
	if err != nil {
		return nil, err
	}
	if err := s.impl.Deallocate(ctx, conn, fleet.AllocationID(req.GetAllocationId()), req.GetBackendRef()); err != nil {
		return nil, statusWithEcho(errToStatus(err), conn)
	}
	return &fleetpb.DeallocateResponse{Echo: echoOf(conn)}, nil
}

func (s *grpcServer) Status(ctx context.Context, req *fleetpb.StatusRequest) (*fleetpb.StatusResponse, error) {
	conn, err := s.connection(req.GetConnection())
	if err != nil {
		return nil, err
	}
	st, err := s.impl.Status(ctx, conn, fleet.AllocationID(req.GetAllocationId()), req.GetBackendRef())
	if err != nil {
		return nil, statusWithEcho(errToStatus(err), conn)
	}
	return &fleetpb.StatusResponse{Status: statusToProto(st), Echo: echoOf(conn)}, nil
}

func (s *grpcServer) Watch(req *fleetpb.WatchRequest, stream fleetpb.FleetBackend_WatchServer) error {
	conn, err := s.connection(req.GetConnection())
	if err != nil {
		return err
	}
	ch, err := s.impl.Watch(stream.Context(), conn, fleet.AllocationID(req.GetAllocationId()), req.GetBackendRef())
	if err != nil {
		return statusWithEcho(errToStatus(err), conn)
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
				Echo:    echoOf(conn),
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

func (s *grpcServer) HealthCheck(ctx context.Context, req *fleetpb.HealthCheckRequest) (*fleetpb.HealthCheckResponse, error) {
	conn, err := s.connection(req.GetConnection())
	if err != nil {
		return nil, err
	}
	if err := s.impl.HealthCheck(ctx, conn); err != nil {
		return nil, statusWithEcho(errToStatus(err), conn)
	}
	return &fleetpb.HealthCheckResponse{Echo: echoOf(conn)}, nil
}

// echoOf is the echo of the connection that a call read and used, nil for
// the platform default.
func echoOf(conn *fleet.Connection) *fleetpb.ConnectionEcho {
	if conn == nil {
		return nil
	}
	return &fleetpb.ConnectionEcho{ConnectionId: conn.ID, ConnectionVersion: conn.Version}
}

// statusWithEcho adds the echo of conn to the status of a failed call with a
// connection, so the host can trust a NotFound or Unimplemented answer.
func statusWithEcho(err error, conn *fleet.Connection) error {
	if err == nil || conn == nil {
		return err
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	withEcho, detailErr := st.WithDetails(echoOf(conn))
	if detailErr != nil {
		return err
	}
	return withEcho.Err()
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
	client fleetpb.FleetBackendClient
	ctx    context.Context // plugin lifetime; per-call deadlines come from the method ctx
	// version is the protocol version that this launch negotiated.
	version int
	// allowedCIDRs is the address allow-list that each connection carries.
	allowedCIDRs []string
	// allowedPorts are the address ports that each connection carries.
	allowedPorts []uint16
	// permissions is the host list of the permission names that a
	// connection test of this plugin may report (knownPermissions).
	permissions []string
	// logger gets the plugin text of a failed connection call.
	logger *slog.Logger
	// fields is the checked field list of the plugin. fieldsErr says why the
	// plugin cannot serve a project connection; it is set at launch.
	fields     []fleet.ConnectionField
	fieldsErr  error
	nameMu     sync.Mutex
	cachedName string
}

func newGRPCClient(ctx context.Context, c fleetpb.FleetBackendClient, version int) *grpcClient {
	return &grpcClient{client: c, ctx: ctx, version: version, logger: slog.Default()}
}

// connection builds the connection field of a request, or nil for the
// platform default. Below version 2 it refuses a connection before any
// request is built: a version 1 plugin ignores the field and would serve the
// call from its platform cluster.
func (c *grpcClient) connection(conn *fleet.Connection) (*fleetpb.Connection, error) {
	if conn == nil {
		return nil, nil
	}
	if c.version < ProtocolV2 {
		return nil, fleet.ErrPluginTooOld
	}
	if c.fieldsErr != nil {
		return nil, ErrCannotServeConnections
	}
	if key, changed := fleet.ChangedFieldKey(c.fields, conn.Settings, conn.Secrets); changed {
		c.logger.Error("fleet plugin: a stored key of the connection has another type in the field list of the plugin; the connection is not used until an owner saves it again",
			"connection_id", conn.ID, "project_id", conn.ProjectID, "key", key)
		return nil, ErrFieldTypeChanged
	}
	if _, missing := fleet.MissingRequiredSecret(c.fields, conn.Secrets); missing {
		return nil, ErrMissingSecret
	}
	return connToProto(conn, c.allowedCIDRs, c.allowedPorts), nil
}

// NotesPluginCalls marks the client as a fleet.PluginCallNoter: it notes
// each request just before it goes to the plugin process, so a refusal in
// connection() is no plugin call.
func (c *grpcClient) NotesPluginCalls() {}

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

func (c *grpcClient) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	if conn != nil && (conn.TenantID != req.TenantID || conn.ProjectID != req.ProjectID) {
		return nil, ErrConnectionOfOtherProject
	}
	pc, err := c.connection(conn)
	if err != nil {
		return nil, err
	}
	fleet.NotePluginCall(ctx)
	resp, err := c.client.Allocate(ctx, &fleetpb.AllocateRequest{Request: reqToProto(req), Connection: pc})
	if err != nil {
		return nil, c.callErr(ctx, conn, err, false)
	}
	// A start that did not use the connection can run on another cluster: the
	// answer goes back with the error, so the caller keeps its reference.
	if err := c.checkEcho(conn, resp.GetEcho()); err != nil {
		if resp.GetAllocation() == nil {
			return nil, err
		}
		return allocFromProto(resp.GetAllocation()), err
	}
	if resp.GetAllocation() == nil {
		return nil, errors.New("fleet plugin: the answer has no allocation")
	}
	return allocFromProto(resp.GetAllocation()), nil
}

func (c *grpcClient) Deallocate(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, backendRef string) error {
	pc, err := c.connection(conn)
	if err != nil {
		return err
	}
	fleet.NotePluginCall(ctx)
	resp, err := c.client.Deallocate(ctx, &fleetpb.DeallocateRequest{AllocationId: int64(id), BackendRef: backendRef, Connection: pc})
	if err != nil {
		return c.callErr(ctx, conn, err, true)
	}
	return c.checkEcho(conn, resp.GetEcho())
}

func (c *grpcClient) Status(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, backendRef string) (fleet.Status, error) {
	pc, err := c.connection(conn)
	if err != nil {
		return fleet.StatusFailed, err
	}
	fleet.NotePluginCall(ctx)
	resp, err := c.client.Status(ctx, &fleetpb.StatusRequest{AllocationId: int64(id), BackendRef: backendRef, Connection: pc})
	if err != nil {
		// NotFound with the echo: the server is gone on the connection.
		return fleet.StatusFailed, c.callErr(ctx, conn, err, true)
	}
	if err := c.checkEcho(conn, resp.GetEcho()); err != nil {
		return fleet.StatusFailed, err
	}
	// An unknown state must not read as the end of the server: the cleanup job
	// stops a server that has ended.
	if status := resp.GetStatus(); statusToProto(statusFromProto(status)) != status {
		return fleet.StatusFailed, fmt.Errorf("fleet plugin: unknown status %v", status)
	}
	return statusFromProto(resp.GetStatus()), nil
}

func (c *grpcClient) Watch(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, backendRef string) (<-chan fleet.StatusUpdate, error) {
	pc, err := c.connection(conn)
	if err != nil {
		return nil, err
	}
	// Derive a cancellable child ctx so the gRPC stream is torn down as
	// soon as the goroutine exits — whether the caller cancelled, the
	// stream closed, or we returned because the caller stopped reading.
	streamCtx, cancel := context.WithCancel(ctx)
	fleet.NotePluginCall(ctx)
	stream, err := c.client.Watch(streamCtx, &fleetpb.WatchRequest{AllocationId: int64(id), BackendRef: backendRef, Connection: pc})
	if err != nil {
		cancel()
		return nil, c.callErr(ctx, conn, err, false)
	}
	out := make(chan fleet.StatusUpdate, 1)
	go func() {
		defer cancel()
		defer close(out)
		for {
			msg, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			// On a connection, a refusal or a failure is a last update, not a
			// clean end. The platform default keeps its earlier form.
			if err != nil {
				if conn == nil || ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
				case out <- fleet.StatusUpdate{Status: fleet.StatusFailed, Err: c.callErr(ctx, conn, err, false)}:
				}
				return
			}
			upd := fleet.StatusUpdate{
				Status:  statusFromProto(msg.GetStatus()),
				Address: msg.GetAddress(),
			}
			if m := msg.GetErrorMessage(); m != "" {
				upd.Err = c.watchErr(conn, m)
			}
			// An update that does not name the connection ends the stream.
			echoErr := c.checkEcho(conn, msg.GetEcho())
			if echoErr != nil {
				upd = fleet.StatusUpdate{Status: fleet.StatusFailed, Err: echoErr}
			}
			select {
			case <-ctx.Done():
				return
			case out <- upd:
			}
			if echoErr != nil {
				return
			}
		}
	}()
	return out, nil
}

func (c *grpcClient) HealthCheck(ctx context.Context, conn *fleet.Connection) error {
	pc, err := c.connection(conn)
	if err != nil {
		return err
	}
	fleet.NotePluginCall(ctx)
	resp, err := c.client.HealthCheck(ctx, &fleetpb.HealthCheckRequest{Connection: pc})
	if err != nil {
		return c.callErr(ctx, conn, err, false)
	}
	return c.checkEcho(conn, resp.GetEcho())
}

// Ping is the host's plugin-liveness probe; not part of fleet.Backend.
func (c *grpcClient) Ping(ctx context.Context) error {
	_, err := c.client.Ping(ctx, &fleetpb.PingRequest{})
	return errFromStatus(ctx, err)
}

func (s *grpcServer) CleanupResolution(ctx context.Context, req *fleetpb.CleanupResolutionRequest) (*fleetpb.CleanupResolutionResponse, error) {
	conn, err := s.connection(req.GetConnection())
	if err != nil {
		return nil, err
	}
	if conn != nil && conn.ProjectID != req.GetProjectId() {
		return nil, errOtherProject
	}
	cleaner, ok := s.impl.(fleet.ResolutionCleaner)
	if !ok {
		return nil, statusWithEcho(errToStatus(fleet.ErrUnsupported), conn)
	}
	if err := cleaner.CleanupResolution(ctx, conn, req.GetProjectId(), req.GetResolutionId(), req.GetConfig()); err != nil {
		return nil, statusWithEcho(errToStatus(err), conn)
	}
	return &fleetpb.CleanupResolutionResponse{Echo: echoOf(conn)}, nil
}

func (c *grpcClient) CleanupResolution(ctx context.Context, conn *fleet.Connection, projectID int64, id string, config map[string]string) error {
	if conn != nil && conn.ProjectID != projectID {
		return ErrConnectionOfOtherProject
	}
	pc, err := c.connection(conn)
	if err != nil {
		return err
	}
	fleet.NotePluginCall(ctx)
	resp, err := c.client.CleanupResolution(ctx, &fleetpb.CleanupResolutionRequest{ResolutionId: id, Config: config, ProjectId: projectID, Connection: pc})
	if err != nil {
		return c.callErr(ctx, conn, err, true)
	}
	return c.checkEcho(conn, resp.GetEcho())
}

func (s *grpcServer) ListServers(ctx context.Context, req *fleetpb.ListServersRequest) (*fleetpb.ListServersResponse, error) {
	conn, err := s.connection(req.GetConnection())
	if err != nil {
		return nil, err
	}
	lister, ok := s.impl.(fleet.ServerLister)
	if !ok {
		return nil, statusWithEcho(errToStatus(fleet.ErrUnsupported), conn)
	}
	servers, err := lister.ListServers(ctx, conn)
	if err != nil {
		return nil, statusWithEcho(errToStatus(err), conn)
	}
	resp := &fleetpb.ListServersResponse{Servers: make([]*fleetpb.RunningServer, 0, len(servers)), Echo: echoOf(conn)}
	for _, server := range servers {
		resp.Servers = append(resp.Servers, &fleetpb.RunningServer{
			BackendRef: server.BackendRef, Label: server.Label, Status: statusToProto(server.Status),
		})
	}
	return resp, nil
}

func (c *grpcClient) ListServers(ctx context.Context, conn *fleet.Connection) ([]fleet.RunningServer, error) {
	pc, err := c.connection(conn)
	if err != nil {
		return nil, err
	}
	fleet.NotePluginCall(ctx)
	resp, err := c.client.ListServers(ctx, &fleetpb.ListServersRequest{Connection: pc})
	if err != nil {
		return nil, c.callErr(ctx, conn, err, false)
	}
	if err := c.checkEcho(conn, resp.GetEcho()); err != nil {
		return nil, err
	}
	servers := make([]fleet.RunningServer, 0, len(resp.GetServers()))
	for _, server := range resp.GetServers() {
		servers = append(servers, fleet.RunningServer{
			BackendRef: server.GetBackendRef(), Label: server.GetLabel(), Status: statusFromProto(server.GetStatus()),
		})
	}
	return servers, nil
}
