package plugin

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/automoto/gg-scale/internal/fleet"
)

// The bounds of the connection field list of a plugin. They are part of the
// plugin protocol, not settings of the server.
const (
	maxConnectionFields = 32
	maxFieldLabel       = 64
	maxFieldHelp        = 256
	maxFieldOptions     = 64
	maxFieldOption      = 128
	maxFieldLength      = 65536
	// maxManifestBytes is the receive limit of a GetManifest answer.
	maxManifestBytes = 1048576
)

// unsafeText reports whether s holds a control character, a character that
// changes the direction of the text around it, or an invisible format
// character (zero-width space, word joiner, byte order mark): a page or a
// log line could then show another text than the plugin sent.
func unsafeText(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || unicode.Is(unicode.Cf, r)
	})
}

// The bounds of the permission names in the answer of a connection test.
const maxPermissionNames = 32

// permissionName is the form of a permission name that a connection test can
// show, for example "create gameserverallocations.allocation.agones.dev".
var permissionName = regexp.MustCompile(`^[A-Za-z0-9 ._:/*-]{1,128}$`)

// ErrNoConnectionFields means that the plugin gave no connection fields, so
// it cannot serve a project connection. It still serves the platform default.
var ErrNoConnectionFields = errors.New("fleet plugin: the plugin gave no connection fields, so it cannot serve a project connection")

// ErrCannotServeConnections is the one error that a caller of a connection
// call, or of ConnectionFields, gets when the field list of the plugin was
// refused or empty. The plugin chose the text of the cause, so the cause goes
// only to the launch log, in a short form.
var ErrCannotServeConnections = fmt.Errorf("fleet plugin: the plugin cannot serve a project connection: %w", fleet.ErrPluginNotAllowed)

// shortText is a text of the plugin in the short form that an error or a log
// line quotes.
func shortText(s string) string {
	return scrubText(s, nil)
}

// ErrMissingSecret means that a connection lacks a value for a required
// secret or key pair field. The host does not send such a connection, and a
// plugin refuses it: a plugin could serve it with other credentials, such as
// those of the cluster it runs in. It is fleet.ErrConnectionSecretMissing, of
// the credentials class.
var ErrMissingSecret = fmt.Errorf("fleet plugin: the connection lacks a required secret, so it is not used: %w", fleet.ErrConnectionSecretMissing)

// ErrFieldTypeChanged means that a stored key of a connection is kept in the
// other form than the field list of the plugin says now: a secret stored as a
// plain setting, or a plain value stored as a secret. The host sends no such
// connection until an owner saves it again.
var ErrFieldTypeChanged = fmt.Errorf("fleet plugin: a stored key of the connection has another type in the field list of the plugin: %w", fleet.ErrPluginNotAllowed)

// changedKey returns a stored key of the connection that is in the wrong form
// for the field list: a setting of a secret field, or a credential of a field
// that is not a secret or key pair field. A key pair field holds its key id
// in the settings and its secret key in the credentials. A key that the list
// does not name is not checked: the plugin does not read it.
func changedKey(fields []fleet.ConnectionField, settings, secrets map[string]string) (string, bool) {
	types := make(map[string]fleet.FieldType, len(fields))
	for _, f := range fields {
		types[f.Key] = f.Type
	}
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		if types[k] == fleet.FieldSecret {
			return k, true
		}
	}
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		t, named := types[k]
		if named && t != fleet.FieldSecret && t != fleet.FieldKeyPair {
			return k, true
		}
	}
	return "", false
}

// missingSecret reports whether secrets lacks a value for a required secret
// or key pair field of fields.
func missingSecret(fields []fleet.ConnectionField, secrets map[string]string) bool {
	for _, f := range fields {
		if !f.Required || (f.Type != fleet.FieldSecret && f.Type != fleet.FieldKeyPair) {
			continue
		}
		if secrets[f.Key] == "" {
			return true
		}
	}
	return false
}

// validateFields checks the connection field list of a plugin. Labels and help
// are text from an operator-installed binary; the pages escape them.
func validateFields(fields []fleet.ConnectionField) error {
	if len(fields) > maxConnectionFields {
		return fmt.Errorf("fleet plugin: %d connection fields, at most %d", len(fields), maxConnectionFields)
	}
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if !fleet.ValidConnectionFieldKey(f.Key) {
			return fmt.Errorf("fleet plugin: connection field key %q is not of the form ^[a-z][a-z0-9_]{0,63}$", shortText(f.Key))
		}
		if seen[f.Key] {
			return fmt.Errorf("fleet plugin: connection field %q is in the list twice", f.Key)
		}
		seen[f.Key] = true
		if err := validateField(f); err != nil {
			return fmt.Errorf("fleet plugin: connection field %q: %w", f.Key, err)
		}
	}
	return nil
}

func validateField(f fleet.ConnectionField) error {
	if f.Type < fleet.FieldText || f.Type > fleet.FieldKeyPair {
		return errors.New("the field type is not one that the host knows")
	}
	if f.Label == "" || len(f.Label) > maxFieldLabel || !utf8.ValidString(f.Label) || unsafeText(f.Label) {
		return fmt.Errorf("the label must be UTF-8 text of 1 to %d bytes, without control or direction characters", maxFieldLabel)
	}
	if len(f.Help) > maxFieldHelp || !utf8.ValidString(f.Help) || unsafeText(f.Help) {
		return fmt.Errorf("the help must be UTF-8 text of at most %d bytes, without control or direction characters", maxFieldHelp)
	}
	if f.MaxLength < 0 || f.MaxLength > maxFieldLength {
		return fmt.Errorf("the max length must be 0 to %d", maxFieldLength)
	}
	if f.Type != fleet.FieldChoice {
		if len(f.Options) > 0 {
			return errors.New("only a choice field has options")
		}
		return nil
	}
	if len(f.Options) == 0 || len(f.Options) > maxFieldOptions {
		return fmt.Errorf("a choice field needs 1 to %d options", maxFieldOptions)
	}
	for _, o := range f.Options {
		if o == "" || len(o) > maxFieldOption || !utf8.ValidString(o) || unsafeText(o) {
			return fmt.Errorf("each option must be UTF-8 text of 1 to %d bytes, without control or direction characters", maxFieldOption)
		}
	}
	return nil
}

// permissionNames keeps the permission names of a connection test answer that
// have the fixed form and hold no secret value of the connection, at most
// maxPermissionNames of them. The names are text that the plugin chose, and a
// caller sees them.
func permissionNames(names []string, secrets fleet.Secrets) []string {
	var out []string
	for _, n := range names {
		if len(out) == maxPermissionNames {
			break
		}
		if !permissionName.MatchString(n) || unsafeText(n) || holdsSecret(n, secrets) {
			continue
		}
		out = append(out, n)
	}
	return out
}

func holdsSecret(s string, secrets fleet.Secrets) bool {
	for _, v := range secrets {
		if v != "" && strings.Contains(s, v) {
			return true
		}
	}
	return false
}
