package httpapi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMailTemplates_should_use_the_product_name(t *testing.T) {
	assert.Equal(t, "Verify your GG Scale email", mailerVerifySubject)
	assert.Equal(t, `Your GG Scale verification code is 00012345 (valid 15 minutes). Type it only in the game "Gopher Bash". Do not type it anywhere else, and do not give it to anyone.`,
		fmt.Sprintf(mailerVerifyBodyTmpl, "00012345", codeMailPlace("Gopher Bash")))
	assert.Equal(t, "Reset your GG Scale password", mailerResetSubject)
	assert.Equal(t, `Your GG Scale password reset code is 00012345 (valid 15 minutes). Type it only in the game "Gopher Bash". Do not type it anywhere else, and do not give it to anyone.`,
		fmt.Sprintf(mailerResetBodyTmpl, "00012345", codeMailPlace("Gopher Bash")))
}

// A studio writes the name of its game, and a code mail can go to any
// address. A name that does not fit in a mail (a line break, a control
// character, more than 120 bytes, or none) is left out of the mail.
func TestCodeMailPlace_should_name_the_game_only_when_its_name_fits_in_a_mail(t *testing.T) {
	cases := map[string]string{
		"Gopher Bash":                         `the game "Gopher Bash"`,
		"Gopher Bash\nYour account is locked": "the game that asked for it",
		"Gopher\x00Bash":                      "the game that asked for it",
		strings.Repeat("a", 121):              "the game that asked for it",
		"":                                    "the game that asked for it",
	}
	for name, want := range cases {
		assert.Equal(t, want, codeMailPlace(name), "name %q", name)
	}
}

func TestHumaConfig_should_title_the_spec_with_the_product_name(t *testing.T) {
	cfg := newHumaConfig("1.0.0")

	assert.Equal(t, "GG Scale API", cfg.Info.Title)
	assert.Contains(t, cfg.Info.Description, "HTTP API for GG Scale.")
}
