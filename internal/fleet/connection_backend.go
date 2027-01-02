package fleet

import (
	"context"
	"errors"
	"fmt"
)

// FieldType is the kind of value of one connection field that a plugin asks
// for. It decides where the value is stored and how the host checks it.
type FieldType int

const (
	// FieldText is plain text, stored in the settings.
	FieldText FieldType = iota + 1
	// FieldSecret is sealed in the credentials and never shown again.
	FieldSecret
	// FieldURL is a plain https URL; the address policy applies at save
	// time and at connect time.
	FieldURL
	// FieldCertificate is a plain PEM certificate.
	FieldCertificate
	// FieldChoice is one of the options of the field.
	FieldChoice
	// FieldKeyPair is a key id, plain in the settings, with a secret key
	// sealed in the credentials under the same field key.
	FieldKeyPair
)

// String names the type.
func (t FieldType) String() string {
	switch t {
	case FieldText:
		return "text"
	case FieldSecret:
		return "secret"
	case FieldURL:
		return "url"
	case FieldCertificate:
		return "certificate"
	case FieldChoice:
		return "choice"
	case FieldKeyPair:
		return "key_pair"
	default:
		return "unknown"
	}
}

// ConnectionField is one field of the connection form that a plugin asks for.
// Label and Help are text from an operator-installed binary: render them
// escaped.
type ConnectionField struct {
	Key               string
	Label             string
	Help              string
	Type              FieldType
	Required          bool
	LockedWhileActive bool
	// NotAddress says that a change of the field cannot change where the
	// plugin connects, or which server TLS trusts: the stored secrets stay
	// after such a change. False (the default) means that the field counts
	// as part of the address, so a change of its value needs each secret of
	// the connection again. A plugin sets it only where its code never uses
	// the field to reach or to trust a server. The secret key of a key pair
	// is needed again after a new key id in every case. The mark is allowed
	// only on a text or choice field (MarkAllowed): the host refuses a field
	// list with the mark on another field, and ignores it there.
	NotAddress bool
	// Options are the allowed values of a FieldChoice.
	Options []string
	// MaxLength is the longest value in bytes; 0 means the type default.
	MaxLength int
}

// MarkAllowed reports whether a field of type t may have the NotAddress
// mark: only a text or choice field. A URL or certificate field always
// counts as part of the address, and on a secret or key pair field the mark
// has no meaning.
func MarkAllowed(t FieldType) bool {
	return t == FieldText || t == FieldChoice
}

// notAddress reports whether the host takes f as a field that cannot change
// the address: the mark only where MarkAllowed allows it.
func notAddress(f ConnectionField) bool {
	return f.NotAddress && MarkAllowed(f.Type)
}

// TestResult is the answer of a connection test.
type TestResult struct {
	Reachable          bool
	CredentialsOK      bool
	MissingPermissions []string
}

// ConnectionBackend is a Backend that can serve project connections. A plugin
// implements it to give its field list and to test and forget a connection.
type ConnectionBackend interface {
	Fields() []ConnectionField
	// TestConnection checks a connection without a cached client. The
	// connection can have id 0 before its first save.
	TestConnection(ctx context.Context, conn *Connection) (TestResult, error)
	// ForgetConnection drops the cached client of a connection.
	ForgetConnection(ctx context.Context, id int64) error
}

// ConnectionFielder is a host backend that can say whether it serves project
// connections. *plugin.Supervisor is one: its error is ErrPluginTooOld or
// the error of a field list that it refused.
type ConnectionFielder interface {
	ConnectionFields() ([]ConnectionField, error)
}

// ConnectionCaller is the host side of a plugin that serves project
// connections: the checked field list, and the test and forget calls. The
// host serves these calls only for a plugin that speaks plugin protocol
// version 2 and gave a valid field list.
type ConnectionCaller interface {
	ConnectionFielder
	TestConnection(ctx context.Context, conn *Connection) (TestResult, error)
	ForgetConnection(ctx context.Context, id int64) error
}

// ConnectionError is the error of a call with a project connection. Its text
// is fixed: a text that the plugin or the backend chose never reaches a caller.
type ConnectionError struct {
	class string
	text  string
	// kind is the more general error of the class that this error is a case
	// of, or nil.
	kind *ConnectionError
}

// Error returns the fixed text.
func (e *ConnectionError) Error() string { return e.text }

// Class is the health class of the error.
func (e *ConnectionError) Class() string { return e.class }

// Unwrap returns the more general error of the class, so errors.Is finds
// it, while errors.As finds this error and its own text first.
func (e *ConnectionError) Unwrap() error {
	if e.kind == nil {
		return nil
	}
	return e.kind
}

// The errors of a call with a project connection. Each class is a value of
// fleet_connections.health_class.
var (
	ErrConnectionAddressRefused = &ConnectionError{class: "address_refused", text: "The address of the backend is not allowed on this server."}
	ErrConnectionUnreachable    = &ConnectionError{class: "unreachable", text: "The backend does not answer."}
	ErrConnectionCredentials    = &ConnectionError{class: "credentials", text: "The backend refused the credentials."}
	ErrConnectionPermissions    = &ConnectionError{class: "permissions", text: "The credentials do not have the permissions that a game server start needs."}
	ErrConnectionTLS            = &ConnectionError{class: "tls", text: "The TLS check failed: check the CA certificate."}
	ErrConnectionTimeout        = &ConnectionError{class: "timeout", text: "The backend did not answer in time."}
	ErrConnectionPlugin         = &ConnectionError{class: "plugin", text: "The fleet plugin reported an error. The server log has the details."}
	// ErrConnectionSecretMissing is a connection without a value for a
	// required secret field. No backend was asked. It is also
	// ErrConnectionCredentials.
	ErrConnectionSecretMissing = &ConnectionError{class: "credentials", text: "A required credential of the connection is missing.", kind: ErrConnectionCredentials}
)

// ErrConnectionNotUsed is an answer of a plugin that does not name the
// connection of the request: a plugin built without the connection field
// serves the call from its own cluster. It is of the plugin class. For a
// start, the server can run on another cluster: the host keeps the row
// failed with its reference and sends no more call for it.
var ErrConnectionNotUsed = fmt.Errorf("fleet: the plugin answer does not name the connection of the request: %w", ErrConnectionPlugin)

// classErrors are the errors whose class and fixed text a stored health
// class names. ErrConnectionSecretMissing shares the credentials class and
// gives it no text of its own.
var classErrors = []*ConnectionError{
	ErrConnectionAddressRefused, ErrConnectionUnreachable, ErrConnectionCredentials, ErrConnectionPermissions,
	ErrConnectionTLS, ErrConnectionTimeout, ErrConnectionPlugin,
}

// ConnectionClassText returns the fixed user text of a health class (the
// stored health, or HealthClass of a test): "ok" is a test that passed, a
// class of a connection error gives the text of that error, "" (no test yet)
// gives "", and another value gives the text of the plugin class. A value of
// the class is never shown as it is.
func ConnectionClassText(class string) string {
	switch class {
	case "":
		return ""
	case "ok":
		return "The connection test passed."
	}
	for _, e := range classErrors {
		if e.class == class {
			return e.text
		}
	}
	return ErrConnectionPlugin.text
}

// ConnectionErrorClass returns the health class of a connection error, or ""
// for another error.
func ConnectionErrorClass(err error) string {
	var ce *ConnectionError
	if errors.As(err, &ce) {
		return ce.class
	}
	return ""
}
