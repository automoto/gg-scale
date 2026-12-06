package projectadmin

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMailNameFallback_should_use_the_product_name(t *testing.T) {
	assert.Equal(t, "a game on GG Scale", mailNameFallback)
}
