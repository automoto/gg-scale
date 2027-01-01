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
	reasonNoSecret    = "missing_secret"
	// reasonNoPlatformDefault is a call with no connection to a plugin that
	// has no platform cluster.
	reasonNoPlatformDefault = "no_platform_default"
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
	case fleet.ErrConnectionSecretMissing:
		code, reason = codes.Unauthenticated, reasonNoSecret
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
		if reasonOf(s) == reasonNoSecret {
			return fleet.ErrConnectionSecretMissing
		}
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
//
// NotFound and Unimplemented make a caller skip a stop or end a row, so on a
// call with a connection they count only when the status names the
// connection (a ConnectionEcho detail), and NotFound only on a stop or a
// state call (notFoundOK). Else the answer is of the plugin class.
func (c *grpcClient) callErr(ctx context.Context, conn *fleet.Connection, err error, notFoundOK bool) error {
	if err == nil || conn == nil {
		return c.mapConnErr(ctx, conn, err)
	}
	mapped := c.mapConnErr(ctx, conn, err)
	if !errors.Is(mapped, fleet.ErrNotFound) && !errors.Is(mapped, fleet.ErrUnsupported) {
		return mapped
	}
	s, _ := status.FromError(err)
	if err := c.checkEcho(conn, echoOfStatus(s)); err != nil {
		return err
	}
	if errors.Is(mapped, fleet.ErrNotFound) && !notFoundOK {
		return fleet.ErrConnectionPlugin
	}
	return mapped
}

// mapConnErr maps the error of a call with no echo check.
func (c *grpcClient) mapConnErr(ctx context.Context, conn *fleet.Connection, err error) error {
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

// checkEcho refuses an answer to a call with conn that does not name conn:
// the plugin did not read the connection field and served the call from its
// own cluster. It catches a plugin that never read the field, not a backend
// that reads it and then ignores it.
func (c *grpcClient) checkEcho(conn *fleet.Connection, e *fleetpb.ConnectionEcho) error {
	if conn == nil || (e.GetConnectionId() == conn.ID && e.GetConnectionVersion() == conn.Version) {
		return nil
	}
	c.logger.Warn("fleet plugin: the answer does not name the connection of the request",
		"connection_id", conn.ID, "connection_version", conn.Version,
		"answer_connection_id", e.GetConnectionId(), "answer_connection_version", e.GetConnectionVersion())
	return fleet.ErrConnectionNotUsed
}

// echoOfStatus returns the ConnectionEcho detail of s, or nil.
func echoOfStatus(s *status.Status) *fleetpb.ConnectionEcho {
	for _, d := range s.Details() {
		if e, ok := d.(*fleetpb.ConnectionEcho); ok {
			return e
		}
	}
	return nil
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
