package fleet_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/netguard"
)

const valueMarker = "tok-VALUEMARKER-5e1a"

// oneAddress resolves each name to one address.
type oneAddress netip.Addr

func (a oneAddress) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.Addr(a)}, nil
}

func valueFields() []fleet.ConnectionField {
	return []fleet.ConnectionField{
		{Key: "api_url", Label: "API URL", Type: fleet.FieldURL, Required: true},
		{Key: "token", Label: "Token", Type: fleet.FieldSecret, Required: true},
		{Key: "region", Label: "Region", Type: fleet.FieldChoice, Options: []string{"eu", "us"}},
		{Key: "ca_cert", Label: "CA", Type: fleet.FieldCertificate},
		{Key: "access_key", Label: "Access key", Type: fleet.FieldKeyPair},
		{Key: "note", Label: "Note", Type: fleet.FieldText, MaxLength: 8},
	}
}

func validValues() (map[string]string, fleet.Secrets) {
	return map[string]string{"api_url": "https://backend.example.net"}, fleet.Secrets{"token": valueMarker}
}

func checkValues(settings map[string]string, secrets fleet.Secrets) error {
	return fleet.CheckConnectionValuesForTest(context.Background(), valueFields(), settings, secrets,
		netguard.Policy{}, oneAddress(netip.MustParseAddr("8.8.8.8")))
}

func testCertificate(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestCheckConnectionValues_should_accept_valid_values(t *testing.T) {
	settings, secrets := validValues()
	settings["region"] = "eu"
	settings["ca_cert"] = testCertificate(t)
	settings["access_key"] = "key-id"
	secrets["access_key"] = "secret-key"

	err := checkValues(settings, secrets)

	assert.NoError(t, err)
}

func TestCheckConnectionValues_should_refuse_a_bad_value(t *testing.T) {
	cases := map[string]func(s map[string]string, c fleet.Secrets){
		"a field not in the field list":  func(s map[string]string, _ fleet.Secrets) { s["kubeconfig"] = "x" },
		"a secret sent as a setting":     func(s map[string]string, _ fleet.Secrets) { s["token"] = valueMarker },
		"a setting sent as a secret":     func(_ map[string]string, c fleet.Secrets) { c["api_url"] = "https://203.0.113.10" },
		"a key that is not valid":        func(s map[string]string, _ fleet.Secrets) { s["Bad Key"] = "x" },
		"a missing required setting":     func(s map[string]string, _ fleet.Secrets) { delete(s, "api_url") },
		"a missing required secret":      func(_ map[string]string, c fleet.Secrets) { delete(c, "token") },
		"an empty required secret":       func(_ map[string]string, c fleet.Secrets) { c["token"] = "" },
		"an http url":                    func(s map[string]string, _ fleet.Secrets) { s["api_url"] = "http://203.0.113.10" },
		"a url with user info":           func(s map[string]string, _ fleet.Secrets) { s["api_url"] = "https://u:p@203.0.113.10" },
		"a private address":              func(s map[string]string, _ fleet.Secrets) { s["api_url"] = "https://10.0.0.1" },
		"a metadata address":             func(s map[string]string, _ fleet.Secrets) { s["api_url"] = "https://169.254.169.254" },
		"a value over the max length":    func(s map[string]string, _ fleet.Secrets) { s["note"] = "123456789" },
		"a secret over the default max":  func(_ map[string]string, c fleet.Secrets) { c["token"] = strings.Repeat("a", 8193) },
		"a choice not in the options":    func(s map[string]string, _ fleet.Secrets) { s["region"] = "mars" },
		"a certificate that is not PEM":  func(s map[string]string, _ fleet.Secrets) { s["ca_cert"] = "not a certificate" },
		"a key pair with no secret key":  func(s map[string]string, _ fleet.Secrets) { s["access_key"] = "key-id" },
		"a key pair with no key id":      func(_ map[string]string, c fleet.Secrets) { c["access_key"] = "secret-key" },
		"a control character in a value": func(s map[string]string, _ fleet.Secrets) { s["note"] = "a\x01b" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			settings, secrets := validValues()
			change(settings, secrets)

			err := checkValues(settings, secrets)

			var fe fleet.ConnectionFieldError
			assert.True(t, errors.As(err, &fe), "got %v", err)
		})
	}
}

// The text of a refused value is shown to the tenant: it names the field and
// never holds the value.
func TestCheckConnectionValues_should_not_show_the_value_in_the_error(t *testing.T) {
	settings, secrets := validValues()
	settings["token"] = valueMarker

	err := checkValues(settings, secrets)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), valueMarker)
}

// A port that FLEET_CONNECTION_ALLOWED_PORTS does not name is refused when
// the connection is saved, in the address class.
func TestCheckConnectionValues_should_refuse_a_port_that_is_not_allowed(t *testing.T) {
	settings, secrets := validValues()
	settings["api_url"] = "https://10.0.0.1:22/"

	err := fleet.CheckConnectionValuesForTest(context.Background(), valueFields(), settings, secrets,
		netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, Ports: []uint16{6443}}, nil)

	var fe fleet.ConnectionFieldError
	assert.Equal(t, []bool{true, true}, []bool{errors.As(err, &fe), strings.Contains(err.Error(), "FLEET_CONNECTION_ALLOWED_PORTS")}, "%v", err)
}

func TestCheckConnectionValues_should_allow_an_address_in_the_allow_list(t *testing.T) {
	settings, secrets := validValues()
	settings["api_url"] = "https://10.0.0.1"

	err := fleet.CheckConnectionValuesForTest(context.Background(), valueFields(), settings, secrets,
		netguard.Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}, nil)

	assert.NoError(t, err)
}
