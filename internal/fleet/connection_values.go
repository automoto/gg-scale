package fleet

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/automoto/gg-scale/internal/netguard"
)

// ConnectionFieldError is a connection value that the host refused. Its text
// names the field key of the field list and never a value, so callers show it
// as it is.
type ConnectionFieldError string

func (e ConnectionFieldError) Error() string { return string(e) }

func fieldError(key, reason string) error {
	return ConnectionFieldError("Field " + key + ": " + reason)
}

// errBadFieldKey is a key that is not a valid field key. The key is not
// named: it is text of the caller in no known form.
const errBadFieldKey = ConnectionFieldError("A field key is not valid.")

// errUnknownFieldKey is a valid key that is not in the field list. The key is
// not named: only a key of the field list comes back in an error text.
const errUnknownFieldKey = ConnectionFieldError("A field is not a field of the plugin.")

// defaultMaxLength is the longest value in bytes of a field whose MaxLength
// is 0. A key pair uses it for the key id and for the secret key.
func defaultMaxLength(t FieldType) int {
	switch t {
	case FieldCertificate:
		return 65536
	case FieldSecret, FieldKeyPair:
		return 8192
	case FieldURL:
		return 2048
	default:
		return 256
	}
}

// storedAsSecret reports whether a field of type t keeps a value in the
// credentials. A key pair keeps its secret key there and its key id in the
// settings.
func storedAsSecret(t FieldType) bool { return t == FieldSecret || t == FieldKeyPair }

// storedAsSetting reports whether a field of type t keeps a value in the
// settings.
func storedAsSetting(t FieldType) bool { return t != FieldSecret }

// ChangedFieldKey returns a stored key of a connection that is in the wrong
// form for the field list: a setting of a secret field, or a credential of a
// field that is not a secret or key pair field. A key that the list does not
// name is not checked: the plugin does not read it. The plugin client sends
// no call with such a connection.
func ChangedFieldKey(fields []ConnectionField, settings map[string]string, secrets Secrets) (string, bool) {
	types := make(map[string]FieldType, len(fields))
	for _, f := range fields {
		types[f.Key] = f.Type
	}
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		if types[k] == FieldSecret {
			return k, true
		}
	}
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		t, named := types[k]
		if named && !storedAsSecret(t) {
			return k, true
		}
	}
	return "", false
}

// MissingRequiredSecret returns a required secret or key pair field of
// fields that secrets has no value for. The plugin client sends no call with
// such a connection.
func MissingRequiredSecret(fields []ConnectionField, secrets map[string]string) (string, bool) {
	for _, f := range fields {
		if !f.Required || !storedAsSecret(f.Type) {
			continue
		}
		if secrets[f.Key] == "" {
			return f.Key, true
		}
	}
	return "", false
}

// checkConnectionValues checks the values of a connection against the field
// list of its plugin: each key is a field, each value is in the form of its
// type (a secret is never accepted as a plain setting), each required field
// has a value, and each value has the length, the option, the certificate
// form or the address that its type needs. A URL is checked with the
// address policy p and the resolver r.
func checkConnectionValues(ctx context.Context, fields []ConnectionField, settings map[string]string, secrets Secrets, p netguard.Policy, r netguard.Resolver) error {
	byKey := make(map[string]ConnectionField, len(fields))
	for _, f := range fields {
		byKey[f.Key] = f
	}
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		f, err := fieldOf(byKey, k)
		if err != nil {
			return err
		}
		if !storedAsSetting(f.Type) {
			return fieldError(k, "is a secret and must not be sent as a plain setting.")
		}
	}
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		f, err := fieldOf(byKey, k)
		if err != nil {
			return err
		}
		if !storedAsSecret(f.Type) {
			return fieldError(k, "is not a secret.")
		}
	}
	for _, f := range fields {
		if err := checkField(ctx, f, settings[f.Key], secrets[f.Key], p, r); err != nil {
			return err
		}
	}
	return nil
}

func fieldOf(byKey map[string]ConnectionField, key string) (ConnectionField, error) {
	if !ValidConnectionFieldKey(key) {
		return ConnectionField{}, errBadFieldKey
	}
	f, ok := byKey[key]
	if !ok {
		return ConnectionField{}, errUnknownFieldKey
	}
	return f, nil
}

// checkField checks the values of one field: plain is its setting and secret
// its credential, each "" when not given.
func checkField(ctx context.Context, f ConnectionField, plain, secret string, p netguard.Policy, r netguard.Resolver) error {
	maxLen := f.MaxLength
	if maxLen == 0 {
		maxLen = defaultMaxLength(f.Type)
	}
	switch f.Type {
	case FieldSecret:
		if f.Required && secret == "" {
			return fieldError(f.Key, "is required.")
		}
		return checkLength(f.Key, secret, maxLen, false)
	case FieldKeyPair:
		if (plain == "") != (secret == "") {
			return fieldError(f.Key, "needs both the key id and the secret key.")
		}
		if f.Required && plain == "" {
			return fieldError(f.Key, "is required.")
		}
		if err := checkLength(f.Key, plain, maxLen, true); err != nil {
			return err
		}
		return checkLength(f.Key, secret, maxLen, false)
	}
	if plain == "" {
		if f.Required {
			return fieldError(f.Key, "is required.")
		}
		return nil
	}
	if err := checkLength(f.Key, plain, maxLen, f.Type != FieldCertificate); err != nil {
		return err
	}
	switch f.Type {
	case FieldURL:
		if err := netguard.CheckURL(ctx, plain, p, r); err != nil {
			// The netguard text names the class of the address, never the
			// address.
			return fieldError(f.Key, err.Error())
		}
	case FieldChoice:
		if !slices.Contains(f.Options, plain) {
			return fieldError(f.Key, "is not one of the options.")
		}
	case FieldCertificate:
		if !validCertificates(plain) {
			return fieldError(f.Key, "is not a PEM certificate.")
		}
	}
	return nil
}

// checkLength refuses a value that is too long or that is not valid text. A
// one-line value has no control character; a certificate and a secret can
// have line breaks, but no NUL.
func checkLength(key, v string, maxLen int, oneLine bool) error {
	if len(v) > maxLen {
		return fieldError(key, "is too long.")
	}
	if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
		return fieldError(key, "is not valid text.")
	}
	if oneLine && strings.ContainsFunc(v, unicode.IsControl) {
		return fieldError(key, "must be one line of text.")
	}
	return nil
}

// validCertificates reports whether v is one or more PEM certificates and
// nothing else but space.
func validCertificates(v string) bool {
	rest := []byte(v)
	n := 0
	for {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return false
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return false
		}
		n++
		rest = next
	}
	return n > 0 && strings.TrimSpace(string(rest)) == ""
}
