package fleet_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

func storedConnection() *fleet.Connection {
	return &fleet.Connection{
		Settings: map[string]string{"api_url": "https://backend.example.net", "region": "eu"},
		Secrets:  fleet.Secrets{"token": valueMarker},
	}
}

func TestMergeConnectionValues_should_keep_the_stored_secret_that_is_not_replaced(t *testing.T) {
	_, secrets := fleet.MergeConnectionValuesForTest(valueFields(), storedConnection(), fleet.ConnectionChange{})

	assert.Equal(t, fleet.Secrets{"token": valueMarker}, secrets)
}

func TestMergeConnectionValues_should_replace_a_named_secret_and_keep_it_with_an_empty_value(t *testing.T) {
	cases := map[string]struct {
		in   fleet.Secrets
		want string
	}{
		"replaced": {in: fleet.Secrets{"token": "new"}, want: "new"},
		"empty":    {in: fleet.Secrets{"token": ""}, want: valueMarker},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, secrets := fleet.MergeConnectionValuesForTest(valueFields(), storedConnection(), fleet.ConnectionChange{Secrets: tc.in})

			assert.Equal(t, tc.want, secrets["token"])
		})
	}
}

// A plugin update can change the type of a stored key. The stored value is
// dropped, never moved to the other form: a credential is never stored as a
// plain setting.
func TestMergeConnectionValues_should_drop_a_stored_value_whose_field_type_changed(t *testing.T) {
	fields := []fleet.ConnectionField{
		{Key: "api_url", Type: fleet.FieldSecret},
		{Key: "token", Type: fleet.FieldText},
		{Key: "region", Type: fleet.FieldChoice, Options: []string{"eu"}},
	}

	settings, secrets := fleet.MergeConnectionValuesForTest(fields, storedConnection(), fleet.ConnectionChange{})

	assert.Equal(t, []any{map[string]string{"region": "eu"}, fleet.Secrets{}}, []any{settings, secrets})
}

func TestMergeConnectionValues_should_replace_all_settings_when_given(t *testing.T) {
	settings, _ := fleet.MergeConnectionValuesForTest(valueFields(), storedConnection(), fleet.ConnectionChange{
		Settings: map[string]string{"api_url": "https://other.example.net", "region": ""},
	})

	assert.Equal(t, map[string]string{"api_url": "https://other.example.net"}, settings)
}

func TestLockedFieldChanged(t *testing.T) {
	fields := []fleet.ConnectionField{
		{Key: "api_url", Type: fleet.FieldURL, LockedWhileActive: true},
		{Key: "token", Type: fleet.FieldSecret},
		{Key: "region", Type: fleet.FieldChoice},
	}
	cases := map[string]struct {
		settings map[string]string
		secrets  fleet.Secrets
		want     bool
	}{
		"nothing changed":        {settings: map[string]string{"api_url": "https://backend.example.net", "region": "eu"}, secrets: fleet.Secrets{"token": valueMarker}, want: false},
		"a secret replaced":      {settings: map[string]string{"api_url": "https://backend.example.net", "region": "eu"}, secrets: fleet.Secrets{"token": "new"}, want: false},
		"an open field changed":  {settings: map[string]string{"api_url": "https://backend.example.net", "region": "us"}, secrets: fleet.Secrets{"token": valueMarker}, want: false},
		"a locked field changed": {settings: map[string]string{"api_url": "https://other.example.net", "region": "eu"}, secrets: fleet.Secrets{"token": valueMarker}, want: true},
		"a locked field removed": {settings: map[string]string{"region": "eu"}, secrets: fleet.Secrets{"token": valueMarker}, want: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := fleet.LockedFieldChangedForTest(fields, storedConnection(), tc.settings, tc.secrets)

			assert.Equal(t, tc.want, got)
		})
	}
}

// A plugin update made the locked api_url a secret. The same value saved
// again as a secret is no locked change, so the owner can repair the
// connection while servers run; another value is a locked change.
func TestLockedFieldChanged_should_compare_the_value_across_both_stored_forms(t *testing.T) {
	fields := []fleet.ConnectionField{{Key: "api_url", Type: fleet.FieldSecret, LockedWhileActive: true}}
	cases := map[string]struct {
		secret string
		want   bool
	}{
		"the same value": {secret: "https://backend.example.net", want: false},
		"another value":  {secret: "https://other.example.net", want: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := fleet.LockedFieldChangedForTest(fields, storedConnection(), map[string]string{}, fleet.Secrets{"api_url": tc.secret})

			assert.Equal(t, tc.want, got)
		})
	}
}

func clearFields() []fleet.ConnectionField {
	return append(valueFields(), fleet.ConnectionField{Key: "hook_secret", Label: "Hook secret", Type: fleet.FieldSecret})
}

func TestMergeConnectionValues_should_clear_a_listed_optional_secret(t *testing.T) {
	cur := storedConnection()
	cur.Secrets["hook_secret"] = valueMarker + "-hook"

	_, secrets := fleet.MergeConnectionValuesForTest(clearFields(), cur, fleet.ConnectionChange{ClearSecrets: []string{"hook_secret"}})

	assert.Equal(t, fleet.Secrets{"token": valueMarker}, secrets)
}

func TestCheckClearSecrets_should_refuse_a_key_that_may_not_be_cleared(t *testing.T) {
	cases := map[string]fleet.ConnectionChange{
		"a required secret":       {ClearSecrets: []string{"token"}},
		"a plain setting":         {ClearSecrets: []string{"region"}},
		"a key with no field":     {ClearSecrets: []string{"other"}},
		"a key cleared and set":   {ClearSecrets: []string{"hook_secret"}, Secrets: fleet.Secrets{"hook_secret": valueMarker}},
		"a key that is not valid": {ClearSecrets: []string{"Bad Key"}},
	}
	for name, ch := range cases {
		t.Run(name, func(t *testing.T) {
			err := fleet.CheckClearSecretsForTest(clearFields(), ch)

			var fe fleet.ConnectionFieldError
			assert.ErrorAs(t, err, &fe)
		})
	}
}

// A key that is not in the field list is text of the caller: the error names
// no key, in ClearSecrets and in the settings and secrets.
func TestConnectionValues_should_not_name_an_unknown_key_in_the_error(t *testing.T) {
	const unknown = "zzz_key"
	errs := map[string]error{
		"clear secrets": fleet.CheckClearSecretsForTest(clearFields(), fleet.ConnectionChange{ClearSecrets: []string{unknown}}),
		"setting":       checkValues(map[string]string{unknown: "value"}, nil),
		"secret":        checkValues(nil, fleet.Secrets{unknown: valueMarker}),
	}
	for name, err := range errs {
		t.Run(name, func(t *testing.T) {
			assert.EqualError(t, err, "A field is not a field of the plugin.")
		})
	}
}

func TestCheckClearSecrets_should_accept_an_optional_secret(t *testing.T) {
	err := fleet.CheckClearSecretsForTest(clearFields(), fleet.ConnectionChange{ClearSecrets: []string{"hook_secret"}})

	assert.NoError(t, err)
}

// After a plugin update that made a plain field secret, the value that is
// still stored in the settings is not shown.
func TestShownSettings_should_leave_out_a_setting_whose_field_is_now_secret(t *testing.T) {
	fields := []fleet.ConnectionField{
		{Key: "api_url", Type: fleet.FieldURL},
		{Key: "region", Type: fleet.FieldSecret},
		{Key: "access_key", Type: fleet.FieldKeyPair},
	}
	settings := map[string]string{"api_url": "https://backend.example.net", "region": valueMarker, "access_key": "key-id", "old": "kept"}

	got := fleet.ShownSettingsForTest(fields, settings)

	assert.Equal(t, map[string]string{"api_url": "https://backend.example.net", "access_key": "key-id", "old": "kept"}, got)
}

func TestTestLimit_should_refuse_a_test_over_the_limit_in_one_minute(t *testing.T) {
	t0 := time.Unix(1000, 0)

	got := fleet.LimitAllowsForTest(2, []time.Time{t0, t0.Add(time.Second), t0.Add(2 * time.Second), t0.Add(61 * time.Second)})

	assert.Equal(t, []bool{true, true, false, true}, got)
}

func TestHealthClass(t *testing.T) {
	cases := map[string]struct {
		res  fleet.TestResult
		err  error
		want string
	}{
		"passed":              {res: fleet.TestResult{Reachable: true, CredentialsOK: true}, want: "ok"},
		"not reachable":       {res: fleet.TestResult{}, want: "unreachable"},
		"credentials refused": {res: fleet.TestResult{Reachable: true}, want: "credentials"},
		"missing permissions": {res: fleet.TestResult{Reachable: true, CredentialsOK: true, MissingPermissions: []string{"list"}}, want: "permissions"},
		"a class error":       {err: fleet.ErrConnectionTLS, want: "tls"},
		"a wrapped class":     {err: fmt.Errorf("fleet: test: %w", fleet.ErrConnectionPermissions), want: "permissions"},
		"a deadline":          {err: context.DeadlineExceeded, want: "timeout"},
		"a wrapped deadline":  {err: fmt.Errorf("fleet: test: %w", context.DeadlineExceeded), want: "timeout"},
		"a sealed value":      {err: fleet.ErrCredentialsNotOpened, want: "credentials"},
		"another error":       {err: errors.New("plugin text"), want: "plugin"},
		"an error and a pass": {res: fleet.TestResult{Reachable: true, CredentialsOK: true}, err: fleet.ErrConnectionTLS, want: "tls"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, fleet.HealthClass(tc.res, tc.err))
		})
	}
}
