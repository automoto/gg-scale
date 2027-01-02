package plugin

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// The NotAddress mark of a field reaches the host over the wire, and a field
// with no mark counts as part of the address.
func TestField_should_carry_the_not_address_mark_over_the_wire(t *testing.T) {
	marked := fleet.ConnectionField{Key: "label", Label: "Label", Type: fleet.FieldText, NotAddress: true}
	plain := fleet.ConnectionField{Key: "host", Label: "Host", Type: fleet.FieldText}

	got := []bool{fieldFromProto(fieldToProto(marked)).NotAddress, fieldFromProto(fieldToProto(plain)).NotAddress}

	assert.Equal(t, []bool{true, false}, got)
}

// The mark is allowed only on a text or choice field. On a URL or certificate
// field it would let a change move the stored secrets to a new host, and on a
// secret or key pair field it has no meaning: the host refuses such a list.
func TestValidateFields_should_allow_the_mark_only_on_a_text_or_choice_field(t *testing.T) {
	fields := map[string]fleet.ConnectionField{
		"text":        {Type: fleet.FieldText},
		"choice":      {Type: fleet.FieldChoice, Options: []string{"us"}},
		"url":         {Type: fleet.FieldURL},
		"certificate": {Type: fleet.FieldCertificate},
		"secret":      {Type: fleet.FieldSecret},
		"key_pair":    {Type: fleet.FieldKeyPair},
	}
	got := map[string]bool{}
	for key, f := range fields {
		f.Key, f.Label, f.NotAddress = key, "Label", true
		got[key] = validateFields([]fleet.ConnectionField{f}) == nil
	}

	assert.Equal(t, map[string]bool{"text": true, "choice": true, "url": false, "certificate": false, "secret": false, "key_pair": false}, got)
}
