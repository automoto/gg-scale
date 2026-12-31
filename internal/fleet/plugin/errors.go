package plugin

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// The reasons of an ErrorReason detail. They tell apart the connection
// errors that share one gRPC code.
const (
	reasonAddress     = "address"
	reasonPermissions = "permissions"
	reasonTLS         = "tls"
)

// pluginTextMax caps the plugin text that the host logs for a failed
// connection call.
const pluginTextMax = 512

// connErrToStatus is the status of a connection error on the plugin side.
// msg is the whole error text: the host logs it and never shows it.
func connErrToStatus(ce *fleet.ConnectionError, msg string) error {
	code, reason := codes.Internal, ""
	switch ce {
	case fleet.ErrConnectionAddressRefused:
		code, reason = codes.PermissionDenied, reasonAddress
	case fleet.ErrConnectionUnreachable:
		code = codes.Unavailable
	case fleet.ErrConnectionCredentials:
		code = codes.Unauthenticated
	case fleet.ErrConnectionPermissions:
		code, reason = codes.FailedPrecondition, reasonPermissions
	case fleet.ErrConnectionTLS:
		code, reason = codes.FailedPrecondition, reasonTLS
	case fleet.ErrConnectionTimeout:
		code = codes.DeadlineExceeded
	}
	st := status.New(code, msg)
	if reason == "" {
		return st.Err()
	}
	detailed, err := st.WithDetails(&fleetpb.ErrorReason{Reason: reason})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

// reasonOf returns the reason of the ErrorReason detail of s, or "".
func reasonOf(s *status.Status) string {
	for _, d := range s.Details() {
		if r, ok := d.(*fleetpb.ErrorReason); ok {
			return r.GetReason()
		}
	}
	return ""
}

// connErrorFor maps the status of a failed connection call to a fixed error.
// A reason that is not one of the fixed set maps to the plugin class.
func connErrorFor(s *status.Status) error {
	switch s.Code() {
	case codes.NotFound:
		return fleet.ErrNotFound
	case codes.Unimplemented:
		return fleet.ErrUnsupported
	case codes.ResourceExhausted:
		return fleet.ErrCapacity
	case codes.Unavailable:
		return fleet.ErrConnectionUnreachable
	case codes.Unauthenticated:
		return fleet.ErrConnectionCredentials
	case codes.DeadlineExceeded:
		return fleet.ErrConnectionTimeout
	case codes.PermissionDenied:
		if reasonOf(s) == reasonAddress {
			return fleet.ErrConnectionAddressRefused
		}
	case codes.FailedPrecondition:
		switch reasonOf(s) {
		case reasonPermissions:
			return fleet.ErrConnectionPermissions
		case reasonTLS:
			return fleet.ErrConnectionTLS
		}
	}
	return fleet.ErrConnectionPlugin
}

// callErr maps the error of a call. A call without a connection keeps the
// mapping of errFromStatus. For a call with a connection, a text that the
// plugin chose never reaches the caller: the caller gets a fixed error, and
// the text goes to the server log with the connection id, without the secret
// values of the connection.
func (c *grpcClient) callErr(ctx context.Context, conn *fleet.Connection, err error) error {
	if err == nil {
		return nil
	}
	if conn == nil {
		return errFromStatus(ctx, err)
	}
	s, _ := status.FromError(err)
	if s.Code() == codes.Canceled || s.Code() == codes.DeadlineExceeded {
		if ctxErr := callerErr(ctx); ctxErr != nil {
			return ctxErr
		}
	}
	mapped := connErrorFor(s)
	c.logPluginText(conn, s.Code().String(), s.Message())
	return mapped
}

// logPluginText logs a text of the plugin for a connection call.
func (c *grpcClient) logPluginText(conn *fleet.Connection, code, text string) {
	c.logger.Warn("fleet plugin: connection call failed",
		"connection_id", conn.ID,
		"connection_version", conn.Version,
		"code", code,
		"plugin_text", scrubText(text, conn.Secrets))
}

// scrubText removes each secret value from a text of the plugin and caps its
// length. The longest value goes first, so a value that holds another value
// is removed whole.
func scrubText(text string, secrets fleet.Secrets) string {
	values := slices.Collect(maps.Values(secrets))
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, v := range values {
		if v != "" {
			text = strings.ReplaceAll(text, v, "[redacted]")
		}
	}
	if len(text) > pluginTextMax {
		text = text[:pluginTextMax]
	}
	return strings.ToValidUTF8(text, "")
}

// watchErr is the error of a Watch update that carries a text of the plugin.
func (c *grpcClient) watchErr(conn *fleet.Connection, text string) error {
	if conn == nil {
		return errors.New(text)
	}
	c.logPluginText(conn, "watch", text)
	return fleet.ErrConnectionPlugin
}
