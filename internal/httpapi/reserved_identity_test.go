package httpapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReservedIdentityID(t *testing.T) {
	hex32 := "0123456789abcdef0123456789abcdef"
	cases := map[string]bool{
		"anon_" + hex32:            true,
		"user_" + hex32:            true,
		"steam:76561197960265728":  true,
		"studio-1001":              false,
		"user_42":                  false,
		"anon_" + hex32 + "0":      false,
		"anon_" + hex32[:31] + "G": false,
		"":                         false,
	}
	for id, want := range cases {
		assert.Equal(t, want, reservedIdentityID(id), id)
	}
}
