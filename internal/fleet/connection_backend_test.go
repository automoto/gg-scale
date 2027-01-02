package fleet_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

func TestConnectionErrors_should_have_the_fixed_class_and_text(t *testing.T) {
	cases := []struct {
		err   error
		class string
		text  string
	}{
		{fleet.ErrConnectionAddressRefused, "address_refused", "The address of the backend is not allowed on this server."},
		{fleet.ErrConnectionUnreachable, "unreachable", "The backend does not answer."},
		{fleet.ErrConnectionCredentials, "credentials", "The backend refused the credentials."},
		{fleet.ErrConnectionPermissions, "permissions", "The credentials do not have the permissions that a game server start needs."},
		{fleet.ErrConnectionTLS, "tls", "The TLS check failed: check the CA certificate."},
		{fleet.ErrConnectionTimeout, "timeout", "The backend did not answer in time."},
		{fleet.ErrConnectionPlugin, "plugin", "The fleet plugin reported an error. The server log has the details."},
	}
	for _, tc := range cases {
		t.Run(tc.class, func(t *testing.T) {
			var ce *fleet.ConnectionError
			ok := errors.As(tc.err, &ce)

			assert.Equal(t, []any{true, tc.class, tc.text}, []any{ok, fleet.ConnectionErrorClass(tc.err), tc.err.Error()})
		})
	}
}

func TestConnectionErrorClass_should_be_empty_for_another_error(t *testing.T) {
	assert.Empty(t, fleet.ConnectionErrorClass(errors.New("other")))
}

func TestFieldType_should_name_each_type(t *testing.T) {
	got := []string{
		fleet.FieldText.String(), fleet.FieldSecret.String(), fleet.FieldURL.String(),
		fleet.FieldCertificate.String(), fleet.FieldChoice.String(), fleet.FieldKeyPair.String(),
		fleet.FieldType(0).String(),
	}

	assert.Equal(t, []string{"text", "secret", "url", "certificate", "choice", "key_pair", "unknown"}, got)
}
