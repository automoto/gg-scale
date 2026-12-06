package webassets_test

import (
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	tokenBlockRe  = regexp.MustCompile(`(?s)(:root|\[data-product="player"\])\s*\{[^}]*\}`)
	colorLiteral  = regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|rgba?\(|hsla?\(`)
	weight500Re   = regexp.MustCompile(`font-weight:\s*500`)
	boxShadowRe   = regexp.MustCompile(`(?:^|[;{\s])box-shadow:\s*([^;}]+)`)
	radiusRe      = regexp.MustCompile(`(?:^|[;{\s])border-radius:\s*([^;}]+)`)
	radiusValueRe = regexp.MustCompile(`^(0|var\(--radius-(compact|card|pill)\))$`)
	reducedRe     = regexp.MustCompile(`(?s)@media \(prefers-reduced-motion: reduce\)\s*\{(.*?)\n\}`)
	noTransformRe = regexp.MustCompile(`(?:^|[;{\s])transform:\s*none`)
	pressRe       = regexp.MustCompile(`(?:^|[;{\s])transform:\s*scale\(0\.95\)`)
	tokenRe       = regexp.MustCompile(`(--[a-z-]+):\s*(#[0-9a-fA-F]{6})\s*;`)
)

func readCSS(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("static/app.css")
	require.NoError(t, err)
	return string(b)
}

// tokens returns the hex tokens of the :root block and the player block.
func tokens(t *testing.T) (root, player map[string]string) {
	t.Helper()
	root, player = map[string]string{}, map[string]string{}
	for _, m := range tokenBlockRe.FindAllStringSubmatch(readCSS(t), -1) {
		dst := root
		if m[1] != ":root" {
			dst = player
		}
		for _, kv := range tokenRe.FindAllStringSubmatch(m[0], -1) {
			dst[kv[1]] = kv[2]
		}
	}
	return root, player
}

func luminance(hex string) float64 {
	ch := func(s string) float64 {
		v, _ := strconv.ParseUint(s, 16, 8)
		c := float64(v) / 255
		if c <= 0.03928 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	h := strings.TrimPrefix(hex, "#")
	return 0.2126*ch(h[0:2]) + 0.7152*ch(h[2:4]) + 0.0722*ch(h[4:6])
}

func contrastRatio(a, b string) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func TestContrastRatio_should_match_known_values(t *testing.T) {
	assert.InDelta(t, 21.0, contrastRatio("#ffffff", "#000000"), 0.01)
	assert.InDelta(t, 1.0, contrastRatio("#777777", "#777777"), 0.01)
}

func TestAppCSS_should_have_no_color_literals_outside_token_blocks(t *testing.T) {
	css := tokenBlockRe.ReplaceAllString(readCSS(t), "")

	assert.Empty(t, colorLiteral.FindAllString(css, -1))
}

func TestAppCSS_should_not_use_font_weight_500(t *testing.T) {
	assert.False(t, weight500Re.MatchString(readCSS(t)))
}

func TestAppCSS_should_not_declare_shadows(t *testing.T) {
	css := readCSS(t)

	for _, m := range boxShadowRe.FindAllStringSubmatch(css, -1) {
		assert.Equal(t, "none", strings.TrimSpace(m[1]))
	}
	assert.Regexp(t, `--pico-box-shadow:\s*none\s*;`, css)
	assert.Regexp(t, `--pico-card-box-shadow:\s*none\s*;`, css)
}

func TestAppCSS_should_use_only_radius_tokens(t *testing.T) {
	matches := radiusRe.FindAllStringSubmatch(readCSS(t), -1)
	require.NotEmpty(t, matches)

	for _, m := range matches {
		for _, v := range splitValues(m[1]) {
			assert.Regexp(t, radiusValueRe, v, m[0])
		}
	}
}

// splitValues splits a CSS value on spaces, keeping var(...) whole.
func splitValues(s string) []string {
	return regexp.MustCompile(`var\([^)]*\)|\S+`).FindAllString(strings.TrimSpace(s), -1)
}

func TestAppCSS_should_turn_off_press_scale_under_reduced_motion(t *testing.T) {
	css := readCSS(t)

	assert.Regexp(t, pressRe, css)
	m := reducedRe.FindStringSubmatch(css)
	require.NotNil(t, m)
	assert.Regexp(t, noTransformRe, m[1])
}

// The spec states its ratios rounded to one decimal, so compare the rounded ratio.
func meets(ratio, specFigure float64) bool {
	return math.Round(ratio*10)/10 >= specFigure
}

func TestTokens_should_meet_contrast(t *testing.T) {
	root, player := tokens(t)
	surfaces := []string{"--canvas", "--canvas-alt", "--surface", "--surface-raised"}
	withNav := append(append([]string{}, surfaces...), "--nav-bg")
	for _, k := range append(withNav, "--text", "--text-muted", "--error", "--success", "--link", "--button-bg", "--button-text") {
		require.Contains(t, root, k)
	}
	require.Contains(t, player, "--link")
	require.Contains(t, player, "--button-bg")

	cases := []struct {
		name string
		fg   string
		bgs  []string
		min  float64
	}{
		{"text", root["--text"], surfaces, 13},
		{"text-muted", root["--text-muted"], withNav, 8.9},
		{"error", root["--error"], surfaces, 5.1},
		{"success", root["--success"], surfaces, 7},
		{"link control panel", root["--link"], withNav, 4.75},
		{"link player", player["--link"], withNav, 7.2},
	}
	for _, c := range cases {
		for _, bg := range c.bgs {
			ratio := contrastRatio(c.fg, root[bg])
			assert.True(t, meets(ratio, c.min), "%s on %s: %.3f, want %.2f", c.name, bg, ratio, c.min)
			assert.GreaterOrEqual(t, ratio, 4.5, c.name+" on "+bg)
		}
	}
	// Focus rings use --link and need 3:1.
	for name, link := range map[string]string{"control panel": root["--link"], "player": player["--link"]} {
		for _, bg := range withNav {
			assert.GreaterOrEqual(t, contrastRatio(link, root[bg]), 3.0, name+" focus on "+bg)
		}
	}
	buttons := []struct {
		name string
		fill string
		min  float64
	}{
		{"control panel", root["--button-bg"], 5.6},
		{"player", player["--button-bg"], 5.4},
	}
	for _, b := range buttons {
		ratio := contrastRatio(root["--button-text"], b.fill)
		assert.True(t, meets(ratio, b.min), "%s button: %.3f, want %.2f", b.name, ratio, b.min)
		assert.GreaterOrEqual(t, ratio, 4.5, b.name+" button")
	}
}

func TestTokens_should_keep_link_and_button_fill_different(t *testing.T) {
	root, player := tokens(t)

	assert.NotEqual(t, root["--link"], root["--button-bg"])
	assert.NotEqual(t, player["--link"], player["--button-bg"])
}

func TestAppCSS_should_not_bold_the_first_nav_context_link(t *testing.T) {
	assert.NotRegexp(t, `\.nav-context a:first-child\s*\{[^}]*font-weight`, readCSS(t))
}

// Pico styles [type=submit] with one attribute selector, which outranks a bare
// `button` selector. The pill rule must name button[type="submit"] too.
func TestAppCSS_should_make_submit_buttons_pills(t *testing.T) {
	m := regexp.MustCompile(`(?s)((?:[^{}]*,\s*)*[^{}]*)\{\s*border-radius:\s*var\(--radius-pill\);`).FindStringSubmatch(readCSS(t))
	require.NotNil(t, m)

	assert.Contains(t, m[1], `button[type="submit"]`)
}

// A field edge needs 3:1 against the card around it and its own fill.
func TestTokens_should_give_field_borders_enough_contrast(t *testing.T) {
	root, _ := tokens(t)
	require.Contains(t, root, "--field-border")

	for _, bg := range []string{"--canvas", "--surface", "--surface-raised"} {
		assert.GreaterOrEqual(t, contrastRatio(root["--field-border"], root[bg]), 3.0, bg)
	}
	assert.Regexp(t, `--pico-form-element-border-color:\s*var\(--field-border\);`, readCSS(t))
}

func TestAppCSS_should_not_use_spaced_capitals(t *testing.T) {
	css := readCSS(t)

	// badge::first-letter only makes the first letter a capital.
	assert.Equal(t, 1, strings.Count(css, "text-transform: uppercase"))
	assert.NotRegexp(t, `letter-spacing:\s*0\.0[4-9]`, css)
}

// The base size is 16px, so 0.75rem is 12px.
func TestAppCSS_should_not_set_text_under_12px(t *testing.T) {
	css := readCSS(t)
	require.Regexp(t, `--pico-font-size:\s*100%;`, css)

	for _, m := range regexp.MustCompile(`font-size:\s*([\d.]+)rem`).FindAllStringSubmatch(css, -1) {
		size, err := strconv.ParseFloat(m[1], 64)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, size, 0.75, m[0])
	}
}
