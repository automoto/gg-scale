package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateXUID(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		valid bool
	}{
		{"empty", "", false},
		{"simple", "1234567890", true},
		{"max length", strings.Repeat("a", 64), true},
		{"too long", strings.Repeat("a", 65), false},
		{"control char", "abc\x00def", false},
		{"unicode ok", "プレイヤー", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.valid, validPrintableName(tt.in, xuidMaxChars))
		})
	}
}

// The schema refuses long text before the handler runs. A request that passes
// the schema gets another status here, because the test has no session.
func TestGameSession_schema_should_limit_text_length(t *testing.T) {
	ip := func(n int) string {
		return `{"public_addr":{"ip":"` + strings.Repeat("a", n) + `","port":7777}}`
	}
	cases := []struct {
		name    string
		path    string
		body    string
		refused bool
	}{
		{"should_accept_title_id_of_128_characters", "/v1/game-session", `{"title_id":"` + strings.Repeat("a", 128) + `"}`, false},
		{"should_refuse_title_id_of_129_characters", "/v1/game-session", `{"title_id":"` + strings.Repeat("a", 129) + `"}`, true},
		{"should_accept_create_ip_of_255_characters", "/v1/game-session", ip(255), false},
		{"should_refuse_create_ip_of_256_characters", "/v1/game-session", ip(256), true},
		{"should_accept_join_ip_of_255_characters", "/v1/game-session/gs_1/join", ip(255), false},
		{"should_refuse_join_ip_of_256_characters", "/v1/game-session/gs_1/join", ip(256), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postEnvelope(t, registerGameSessionRoutes, http.MethodPost, tc.path, tc.body)

			assert.Equal(t, tc.refused, rec.Code == http.StatusUnprocessableEntity, rec.Body.String())
		})
	}
}

// The 1..32-rune bound is enforced by the presence schema (huma counts runes).
// These are the rejection cases (→ 422). The accepted 32-rune multibyte case —
// the one that proves runes, not bytes — is asserted end-to-end in the
// integration suite (TestPresence_accepts_custom_status_rejects_empty), where a
// real DB backs the write.
func TestPresenceStatus_schema_rejects_out_of_range(t *testing.T) {
	cases := map[string]string{
		"empty":        "",
		"33 ascii":     strings.Repeat("a", 33),
		"33 multibyte": strings.Repeat("あ", 33), // 99 bytes, 33 runes
	}
	for name, status := range cases {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"status": status})
			assert.NoError(t, err)
			rec := postEnvelope(t, registerPresence, http.MethodPut, "/v1/presence", string(body))
			assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		})
	}
}
