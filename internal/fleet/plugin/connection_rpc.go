package plugin

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// The RPCs of plugin protocol version 2 that serve project connections.

func fieldTypeToProto(t fleet.FieldType) fleetpb.FieldType {
	switch t {
	case fleet.FieldText:
		return fleetpb.FieldType_FIELD_TYPE_TEXT
	case fleet.FieldSecret:
		return fleetpb.FieldType_FIELD_TYPE_SECRET
	case fleet.FieldURL:
		return fleetpb.FieldType_FIELD_TYPE_URL
	case fleet.FieldCertificate:
		return fleetpb.FieldType_FIELD_TYPE_CERTIFICATE
	case fleet.FieldChoice:
		return fleetpb.FieldType_FIELD_TYPE_CHOICE
	case fleet.FieldKeyPair:
		return fleetpb.FieldType_FIELD_TYPE_KEY_PAIR
	default:
		return fleetpb.FieldType_FIELD_TYPE_UNSPECIFIED
	}
}

// fieldTypeFromProto returns the field type, or 0 for a type that this host
// does not know.
func fieldTypeFromProto(t fleetpb.FieldType) fleet.FieldType {
	switch t {
	case fleetpb.FieldType_FIELD_TYPE_TEXT:
		return fleet.FieldText
	case fleetpb.FieldType_FIELD_TYPE_SECRET:
		return fleet.FieldSecret
	case fleetpb.FieldType_FIELD_TYPE_URL:
		return fleet.FieldURL
	case fleetpb.FieldType_FIELD_TYPE_CERTIFICATE:
		return fleet.FieldCertificate
	case fleetpb.FieldType_FIELD_TYPE_CHOICE:
		return fleet.FieldChoice
	case fleetpb.FieldType_FIELD_TYPE_KEY_PAIR:
		return fleet.FieldKeyPair
	default:
		return 0
	}
}

func fieldToProto(f fleet.ConnectionField) *fleetpb.ConnectionField {
	var maxLength int32
	if f.MaxLength > 0 && f.MaxLength <= maxFieldLength {
		maxLength = int32(f.MaxLength) //nolint:gosec // bounded above
	}
	return &fleetpb.ConnectionField{
		Key:               f.Key,
		Label:             f.Label,
		Help:              f.Help,
		Type:              fieldTypeToProto(f.Type),
		Required:          f.Required,
		LockedWhileActive: f.LockedWhileActive,
		NotAddress:        f.NotAddress,
		Options:           f.Options,
		MaxLength:         maxLength,
	}
}

func fieldFromProto(p *fleetpb.ConnectionField) fleet.ConnectionField {
	return fleet.ConnectionField{
		Key:               p.GetKey(),
		Label:             p.GetLabel(),
		Help:              p.GetHelp(),
		Type:              fieldTypeFromProto(p.GetType()),
		Required:          p.GetRequired(),
		LockedWhileActive: p.GetLockedWhileActive(),
		NotAddress:        p.GetNotAddress(),
		Options:           p.GetOptions(),
		MaxLength:         int(p.GetMaxLength()),
	}
}

// connectionBackend returns the backend as a ConnectionBackend, or a status
// that refuses the call.
func (s *grpcServer) connectionBackend() (fleet.ConnectionBackend, error) {
	if s.version < ProtocolV2 {
		return nil, status.Error(codes.FailedPrecondition, "fleet plugin: a connection call at plugin protocol version 1")
	}
	cb, ok := s.impl.(fleet.ConnectionBackend)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "fleet plugin: this backend does not serve a project connection")
	}
	return cb, nil
}

// GetManifest returns the connection fields of the backend, or none when it
// cannot serve a project connection.
func (s *grpcServer) GetManifest(context.Context, *fleetpb.GetManifestRequest) (*fleetpb.GetManifestResponse, error) {
	cb, ok := s.impl.(fleet.ConnectionBackend)
	if !ok {
		return &fleetpb.GetManifestResponse{}, nil
	}
	fields := cb.Fields()
	_, labelSearch := s.impl.(fleet.ResolutionCleaner)
	resp := &fleetpb.GetManifestResponse{Fields: make([]*fleetpb.ConnectionField, 0, len(fields)), LabelSearch: labelSearch}
	for _, f := range fields {
		resp.Fields = append(resp.Fields, fieldToProto(f))
	}
	return resp, nil
}

func (s *grpcServer) TestConnection(ctx context.Context, req *fleetpb.TestConnectionRequest) (*fleetpb.TestConnectionResponse, error) {
	cb, err := s.connectionBackend()
	if err != nil {
		return nil, err
	}
	if req.GetConnection() == nil {
		return nil, status.Error(codes.InvalidArgument, "fleet plugin: a connection test needs a connection")
	}
	if _, missing := fleet.MissingRequiredSecret(cb.Fields(), req.GetConnection().GetSecrets()); missing {
		return nil, connErrToStatus(fleet.ErrConnectionSecretMissing, ErrMissingSecret.Error())
	}
	conn := connFromProto(req.GetConnection())
	res, err := cb.TestConnection(ctx, conn)
	if err != nil {
		return nil, statusWithEcho(errToStatus(err), conn)
	}
	return &fleetpb.TestConnectionResponse{
		Reachable:          res.Reachable,
		CredentialsOk:      res.CredentialsOK,
		MissingPermissions: res.MissingPermissions,
		Echo:               echoOf(conn),
	}, nil
}

func (s *grpcServer) ForgetConnection(ctx context.Context, req *fleetpb.ForgetConnectionRequest) (*fleetpb.ForgetConnectionResponse, error) {
	cb, err := s.connectionBackend()
	if err != nil {
		return nil, err
	}
	if err := cb.ForgetConnection(ctx, req.GetConnectionId()); err != nil {
		return nil, errToStatus(err)
	}
	return &fleetpb.ForgetConnectionResponse{}, nil
}

// TestConnection asks the plugin to check conn. The answer carries no text
// of the plugin other than the permission names, which are checked.
func (c *grpcClient) TestConnection(ctx context.Context, conn *fleet.Connection) (fleet.TestResult, error) {
	if conn == nil {
		return fleet.TestResult{}, fleet.ErrConnectionNotFound
	}
	if conn.ID == 0 {
		// An answer with no echo reads as id 0 and version 0. An unsaved
		// connection gets a random version, so only a plugin that read it can
		// name it back.
		unsaved := *conn
		unsaved.Version = unsavedVersion()
		conn = &unsaved
	}
	pc, err := c.connection(conn)
	if err != nil {
		return fleet.TestResult{}, err
	}
	fleet.NotePluginCall(ctx)
	resp, err := c.client.TestConnection(ctx, &fleetpb.TestConnectionRequest{Connection: pc})
	if err != nil {
		return fleet.TestResult{}, c.callErr(ctx, conn, err, false)
	}
	if err := c.checkEcho(conn, resp.GetEcho()); err != nil {
		return fleet.TestResult{}, err
	}
	return fleet.TestResult{
		Reachable:          resp.GetReachable(),
		CredentialsOK:      resp.GetCredentialsOk(),
		MissingPermissions: permissionNames(resp.GetMissingPermissions(), c.permissions),
	}, nil
}

// unsavedVersion is a random positive version for the test of an unsaved
// connection.
func unsavedVersion() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.BigEndian.Uint64(b[:])>>1) + 1
}

// ForgetConnection asks the plugin to drop its cached client of the
// connection.
func (c *grpcClient) ForgetConnection(ctx context.Context, id int64) error {
	if c.version < ProtocolV2 {
		return fleet.ErrPluginTooOld
	}
	_, err := c.client.ForgetConnection(ctx, &fleetpb.ForgetConnectionRequest{ConnectionId: id})
	// The request carries no connection and no secret, so there is no echo.
	return c.mapConnErr(ctx, &fleet.Connection{ID: id}, err)
}

// fetchFields asks the plugin for its connection fields and checks them.
func (c *grpcClient) fetchFields(ctx context.Context) ([]fleet.ConnectionField, error) {
	if c.version < ProtocolV2 {
		return nil, fleet.ErrPluginTooOld
	}
	// go-plugin sets the receive limit of the channel to the maximum. A field
	// list is small, so this call has its own limit.
	resp, err := c.client.GetManifest(ctx, &fleetpb.GetManifestRequest{}, grpc.MaxCallRecvMsgSize(maxManifestBytes))
	if err != nil {
		return nil, fmt.Errorf("fleet plugin: GetManifest: %w", err)
	}
	if len(resp.GetFields()) == 0 {
		return nil, ErrNoConnectionFields
	}
	fields := make([]fleet.ConnectionField, 0, len(resp.GetFields()))
	for _, f := range resp.GetFields() {
		fields = append(fields, fieldFromProto(f))
	}
	if err := validateFields(fields); err != nil {
		return nil, err
	}
	if !resp.GetLabelSearch() {
		return nil, ErrNoLabelSearch
	}
	return fields, nil
}

// ErrNoLabelSearch is a plugin that serves connections but cannot find and
// end a server by the label of its start. The host ends a server whose start
// did not write its reference that way, so it refuses such a project plugin.
var ErrNoLabelSearch = errors.New("fleet plugin: the plugin cannot end a server by the label of its start (no CleanupResolution)")

// Fields returns the checked connection fields of the plugin, or nil when it
// cannot serve a project connection.
func (c *grpcClient) Fields() []fleet.ConnectionField {
	if c.fieldsErr != nil {
		return nil
	}
	return slices.Clone(c.fields)
}

// ConnectionFields returns the checked connection fields of the plugin, or a
// fixed error when it cannot serve a project connection. The cause is in the
// launch log only.
func (c *grpcClient) ConnectionFields() ([]fleet.ConnectionField, error) {
	if c.version < ProtocolV2 {
		return nil, fleet.ErrPluginTooOld
	}
	if c.fieldsErr != nil {
		return nil, ErrCannotServeConnections
	}
	return slices.Clone(c.fields), nil
}
