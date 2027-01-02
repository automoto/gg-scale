package fleet_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

func TestConnectionClassText(t *testing.T) {
	tests := map[string]string{
		"ok":              "The connection test passed.",
		"address_refused": fleet.ErrConnectionAddressRefused.Error(),
		"unreachable":     fleet.ErrConnectionUnreachable.Error(),
		"credentials":     fleet.ErrConnectionCredentials.Error(),
		"permissions":     fleet.ErrConnectionPermissions.Error(),
		"tls":             fleet.ErrConnectionTLS.Error(),
		"timeout":         fleet.ErrConnectionTimeout.Error(),
		"plugin":          fleet.ErrConnectionPlugin.Error(),
		"unknown":         fleet.ErrConnectionPlugin.Error(),
		"<script>":        fleet.ErrConnectionPlugin.Error(),
		"":                "",
	}
	for class, want := range tests {
		t.Run("should_give_the_fixed_text_of_"+class, func(t *testing.T) {
			assert.Equal(t, want, fleet.ConnectionClassText(class))
		})
	}
}
