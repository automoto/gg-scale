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
