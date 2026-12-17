package httpapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIdentityKindOf(t *testing.T) {
	hex32 := "0123456789abcdef0123456789abcdef"
	cases := map[string]identityKind{
		"anon_" + hex32:            identityGenerated,
		"user_" + hex32:            identityGenerated,
		"steam:76561197960265728":  identitySteam,
		"studio-1001":              identityCustom,
		"user_1001":                identityCustom,
		"anon_" + hex32 + "0":      identityCustom,
		"anon_" + hex32[:31] + "G": identityCustom,
		"user_":                    identityCustom,
		"":                         identityCustom,
	}
	for id, want := range cases {
		assert.Equal(t, want, identityKindOf(id), id)
	}
}
