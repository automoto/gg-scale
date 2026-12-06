package httpapi

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMailTemplates_should_use_the_product_name(t *testing.T) {
	assert.Equal(t, "Verify your GG Scale email", mailerVerifySubject)
	assert.Equal(t, "Your GG Scale verification code is 123456 (valid 15 minutes).", fmt.Sprintf(mailerVerifyBodyTmpl, "123456"))
	assert.Equal(t, "Reset your GG Scale password", mailerResetSubject)
	assert.Equal(t, "Your GG Scale password reset code is 123456 (valid 15 minutes).", fmt.Sprintf(mailerResetBodyTmpl, "123456"))
}

func TestHumaConfig_should_title_the_spec_with_the_product_name(t *testing.T) {
	cfg := newHumaConfig("1.0.0")

	assert.Equal(t, "GG Scale API", cfg.Info.Title)
	assert.Contains(t, cfg.Info.Description, "HTTP API for GG Scale.")
}
