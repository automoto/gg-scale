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

// Each class that HealthClass gives has a text of its own class.
func TestConnectionClassText_should_match_the_class_of_each_error(t *testing.T) {
	for _, err := range []*fleet.ConnectionError{
		fleet.ErrConnectionAddressRefused, fleet.ErrConnectionUnreachable, fleet.ErrConnectionCredentials,
		fleet.ErrConnectionPermissions, fleet.ErrConnectionTLS, fleet.ErrConnectionTimeout, fleet.ErrConnectionPlugin,
	} {
		assert.Equal(t, err.Error(), fleet.ConnectionClassText(err.Class()))
	}
}
