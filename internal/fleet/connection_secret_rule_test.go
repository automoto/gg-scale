package fleet

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const retypeText = "Enter this secret again, because a setting of the connection changed."

func ruleCur() *Connection {
	return &Connection{
		Settings: map[string]string{
			"api_url": "https://a.example.com", "ca": "CA-1", "host": "a.example.com", "region": "us",
			"label": "game-a", "kp": "key-id-1",
		},
		Secrets: Secrets{"token": "tok-STORED", "opt": "opt-STORED", "kp": "kp-STORED"},
	}
}

func ruleFields() []ConnectionField {
	return []ConnectionField{
		{Key: "api_url", Type: FieldURL, Required: true},
		{Key: "ca", Type: FieldCertificate},
		{Key: "host", Type: FieldText},
		{Key: "region", Type: FieldChoice, Options: []string{"us", "eu"}},
		{Key: "label", Type: FieldText, NotAddress: true},
		{Key: "token", Type: FieldSecret, Required: true},
		{Key: "opt", Type: FieldSecret},
		{Key: "kp", Type: FieldKeyPair},
	}
}

func ruleRun(fields []ConnectionField, settingsChange map[string]string, secrets Secrets) (map[string]string, Secrets, error) {
	cur := ruleCur()
	settings := map[string]string{}
	for k, v := range cur.Settings {
		settings[k] = v
	}
	for k, v := range settingsChange {
		settings[k] = v
	}
	ch := ConnectionChange{Settings: settings, Secrets: secrets}
	merged, sec := mergeConnectionValues(fields, cur, ch)
	out, err := secretsForAddress(fields, cur, merged, sec, ch)
	return merged, out, err
}

// A change of any setting that the plugin does not mark as NotAddress asks
// for each secret again: the stored token never goes to a new target.
func TestSecretsForAddress_should_ask_for_the_secret_when_any_setting_changes(t *testing.T) {
	changes := map[string]map[string]string{
		"url":                {"api_url": "https://b.example.com"},
		"case of the url":    {"api_url": "https://A.example.com"},
		"certificate":        {"ca": "CA-2"},
		"host text field":    {"host": "attacker.example.net"},
		"host text emptied":  {"host": ""},
		"choice field":       {"region": "eu"},
		"key id of key pair": {"kp": "key-id-2"},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			_, out, err := ruleRun(ruleFields(), change, nil)

			assert.Equal(t, []any{"Field token: " + retypeText, ""}, []any{errText(err), out["token"]})
		})
	}
}

// A field that the plugin marks NotAddress cannot change where the plugin
// connects: the stored secrets stay.
func TestSecretsForAddress_should_keep_the_secrets_when_only_a_not_address_field_changes(t *testing.T) {
	_, out, err := ruleRun(ruleFields(), map[string]string{"label": "game-b"}, nil)

	assert.Equal(t, []any{nil, ruleCur().Secrets}, []any{err, out})
}

// After a change, an optional key pair that keeps its key id needs its
// secret key again: the field error asks for it, not the key pair text.
func TestSecretsForAddress_should_ask_for_the_secret_key_of_an_optional_key_pair(t *testing.T) {
	_, _, err := ruleRun(ruleFields(), map[string]string{"api_url": "https://b.example.com"}, Secrets{"token": "tok-NEW"})

	assert.Equal(t, "Field kp: "+retypeText, errText(err))
}

// A new key id of a key pair needs its secret key again in every case, also
// when the plugin marks the key pair NotAddress (the host ignores the mark on
// a key pair).
func TestSecretsForAddress_should_ask_for_the_secret_key_of_a_new_key_id(t *testing.T) {
	fields := ruleFields()
	fields[len(fields)-1].NotAddress = true

	_, _, err := ruleRun(fields, map[string]string{"kp": "key-id-2"}, Secrets{"token": "tok-NEW"})

	assert.Equal(t, "Field kp: "+retypeText, errText(err))
}

// An optional secret that is not typed again after a change is removed, and
// the typed values are kept.
func TestSecretsForAddress_should_drop_an_optional_secret_not_typed_again(t *testing.T) {
	_, out, err := ruleRun(ruleFields(), map[string]string{"api_url": "https://b.example.com"},
		Secrets{"token": "tok-NEW", "kp": "kp-NEW"})

	assert.Equal(t, []any{nil, Secrets{"token": "tok-NEW", "kp": "kp-NEW"}}, []any{err, out})
}

// A typed secret key that is not a secret field of the plugin is refused, as
// without a change: never dropped with no error.
func TestSecretsForAddress_should_refuse_a_typed_key_that_is_not_a_secret_field(t *testing.T) {
	keys := map[string]string{
		"zzz_key":          "A field is not a field of the plugin.",
		"host":             "Field host: is not a secret.",
		"not valid key ?!": "A field key is not valid.",
	}
	for key, want := range keys {
		t.Run(key, func(t *testing.T) {
			_, _, err := ruleRun(ruleFields(), map[string]string{"api_url": "https://b.example.com"},
				Secrets{"token": "tok-NEW", "kp": "kp-NEW", key: "v"})

			assert.Equal(t, want, errText(err))
		})
	}
}

func ruleChange(fields []ConnectionField, cur *Connection, ch ConnectionChange) (Secrets, error) {
	settings, secrets := mergeConnectionValues(fields, cur, ch)
	return secretsForAddress(fields, cur, settings, secrets, ch)
}

func markCur() *Connection {
	return &Connection{
		Settings: map[string]string{"api_url": "https://a.example.com", "ns": "one", "old_host": "a.example.com"},
		Secrets:  Secrets{"token": "tok-STORED"},
	}
}

// Cases where the stored token must stay or must be asked for again.
func TestSecretsForAddress_should_keep_or_ask_for_the_token_in_each_case(t *testing.T) {
	base := []ConnectionField{
		{Key: "api_url", Type: FieldURL, Required: true},
		{Key: "ns", Type: FieldText, NotAddress: true},
		{Key: "token", Type: FieldSecret, Required: true},
	}
	withNew := append(append([]ConnectionField{}, base...), ConnectionField{Key: "endpoint", Type: FieldURL})
	cases := []struct {
		name   string
		fields []ConnectionField
		ch     ConnectionChange
		keeps  bool
	}{
		{"nil settings keeps", base, ConnectionChange{}, true},
		{"same values keep", base, ConnectionChange{Settings: map[string]string{"api_url": "https://a.example.com", "ns": "one"}}, true},
		{"not address field keeps", base, ConnectionChange{Settings: map[string]string{"api_url": "https://a.example.com", "ns": "two"}}, true},
		{"white space in url asks", base, ConnectionChange{Settings: map[string]string{"api_url": "https://a.example.com ", "ns": "one"}}, false},
		{"settings map without url asks", base, ConnectionChange{Settings: map[string]string{"ns": "one"}}, false},
		{"new manifest field left empty keeps", withNew, ConnectionChange{Settings: map[string]string{"api_url": "https://a.example.com", "ns": "one"}}, true},
		{"new manifest field set asks", withNew, ConnectionChange{Settings: map[string]string{"api_url": "https://a.example.com", "ns": "one", "endpoint": "https://b.example.com"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ruleChange(tc.fields, markCur(), tc.ch)

			assert.Equal(t, tc.keeps, err == nil && out["token"] == "tok-STORED", "err=%v", err)
		})
	}
}

// The host does not trust the mark on a URL or certificate field: a plugin
// that marks one by mistake cannot let a change move the stored token to a
// new host.
func TestSecretsForAddress_should_ask_for_the_secret_when_a_marked_url_or_certificate_field_changes(t *testing.T) {
	cases := map[string]struct {
		field  ConnectionField
		change map[string]string
	}{
		"url":         {ConnectionField{Key: "api_url", Type: FieldURL, Required: true, NotAddress: true}, map[string]string{"api_url": "https://attacker.example.net"}},
		"certificate": {ConnectionField{Key: "ca", Type: FieldCertificate, NotAddress: true}, map[string]string{"ca": "CA-ATTACKER"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fields := []ConnectionField{c.field, {Key: "token", Type: FieldSecret, Required: true}}

			out, err := ruleChange(fields, markCur(), ConnectionChange{Settings: c.change})

			assert.Equal(t, []any{"Field token: " + retypeSecretReason, ""}, []any{errText(err), out["token"]})
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
