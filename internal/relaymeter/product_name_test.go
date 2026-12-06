package relaymeter

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWarningEmails_should_use_the_product_name(t *testing.T) {
	assert.Equal(t, "Your GG Scale relay usage is at 80% of this month's allowance", warn80Email(8, 10).subject)
	assert.Equal(t, "Your GG Scale relay allowance for this month is used up", warn100Email(10).subject)
}
