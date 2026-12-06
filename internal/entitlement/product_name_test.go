package entitlement

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestChangeEmail_should_use_the_product_name(t *testing.T) {
	subject, _ := changeEmail(stateDiff{})

	assert.Equal(t, "Your GG Scale plan was updated", subject)
}
