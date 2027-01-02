package fleetpb

// This file is written by hand: protoc does not touch it.
//
// The generated String method prints every field, so it prints the opened
// secrets of a Connection. fmt and slog use the methods below first: each
// writes the message with every secret value replaced. String, prototext and
// protojson still print the values: never call them on a message that holds a
// Connection.

import (
	"fmt"
	"io"
	"log/slog"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

const redactedValue = "[redacted]"

// connectionHolder is a request message with a connection field.
type connectionHolder interface {
	proto.Message
	GetConnection() *Connection
}

// redactSecrets replaces each secret value of a connection in place. Call it
// on a copy only.
func redactSecrets(c *Connection) {
	if c == nil {
		return
	}
	for k := range c.Secrets {
		c.Secrets[k] = redactedValue
	}
}

// redactedCopy returns a deep copy of the connection with each secret value
// replaced.
func redactedCopy(c *Connection) *Connection {
	cp, _ := proto.Clone(c).(*Connection)
	redactSecrets(cp)
	return cp
}

// redactedText writes a request message with the secrets of its connection
// replaced. proto.Clone copies the connection and its maps, so the request
// of the caller does not change.
func redactedText(m connectionHolder) string {
	cp, _ := proto.Clone(m).(connectionHolder)
	redactSecrets(cp.GetConnection())
	return prototext.Format(cp)
}

// writeRedacted writes the text for every verb, or <nil> for a nil message.
func writeRedacted(f fmt.State, m connectionHolder, isNil bool) {
	if isNil {
		_, _ = io.WriteString(f, "<nil>")
		return
	}
	_, _ = io.WriteString(f, redactedText(m))
}

// Format writes the connection with each secret value replaced, for every
// verb.
func (x *Connection) Format(f fmt.State, _ rune) {
	if x == nil {
		_, _ = io.WriteString(f, "<nil>")
		return
	}
	_, _ = io.WriteString(f, prototext.Format(redactedCopy(x)))
}

// LogValue logs the connection with each secret value replaced.
func (x *Connection) LogValue() slog.Value {
	if x == nil {
		return slog.StringValue("<nil>")
	}
	return slog.StringValue(prototext.Format(redactedCopy(x)))
}

// MarshalJSON writes the connection with each secret value replaced, so a
// struct or a log record that holds a request message shows no secret.
func (x *Connection) MarshalJSON() ([]byte, error) {
	if x == nil {
		return []byte("null"), nil
	}
	return protojson.Marshal(redactedCopy(x))
}

// Format writes the request with the secrets of its connection replaced.
func (x *AllocateRequest) Format(f fmt.State, _ rune) { writeRedacted(f, x, x == nil) }

// Format writes the request with the secrets of its connection replaced.
func (x *DeallocateRequest) Format(f fmt.State, _ rune) { writeRedacted(f, x, x == nil) }

// Format writes the request with the secrets of its connection replaced.
func (x *StatusRequest) Format(f fmt.State, _ rune) { writeRedacted(f, x, x == nil) }

// Format writes the request with the secrets of its connection replaced.
func (x *WatchRequest) Format(f fmt.State, _ rune) { writeRedacted(f, x, x == nil) }

// Format writes the request with the secrets of its connection replaced.
func (x *HealthCheckRequest) Format(f fmt.State, _ rune) { writeRedacted(f, x, x == nil) }

// Format writes the request with the secrets of its connection replaced.
func (x *CleanupResolutionRequest) Format(f fmt.State, _ rune) { writeRedacted(f, x, x == nil) }

// Format writes the request with the secrets of its connection replaced.
func (x *ListServersRequest) Format(f fmt.State, _ rune) { writeRedacted(f, x, x == nil) }

// Format writes the request with the secrets of its connection replaced.
func (x *TestConnectionRequest) Format(f fmt.State, _ rune) { writeRedacted(f, x, x == nil) }
