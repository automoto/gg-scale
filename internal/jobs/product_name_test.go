package jobs

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStorageWarnEmail_should_use_the_product_name(t *testing.T) {
	_, full := storageWarnEmail("Acme", 100, 100, 100)
	_, warn := storageWarnEmail("Acme", 90, 100, 80)

	assert.Contains(t, full, "Your GG Scale tenant")
	assert.Contains(t, warn, "Your GG Scale tenant")
}
