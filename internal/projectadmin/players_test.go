package projectadmin

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMailSafeName(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain name kept", "Doomerang", "Doomerang"},
		{"digits and the allowed marks kept", "Mario & Luigi: Paper Jam 2!", "Mario & Luigi: Paper Jam 2!"},
		{"apostrophe comma and hyphen kept", "Assassin's Creed, Re-Mix", "Assassin's Creed, Re-Mix"},
		{"letters of other scripts kept", "Süper Güme", "Süper Güme"},
		{"combining marks kept", "खेल", "खेल"},
		{"forty characters kept", strings.Repeat("a", 40), strings.Repeat("a", 40)},
		{"forty two-byte characters kept", strings.Repeat("é", 40), strings.Repeat("é", 40)},
		{"forty-one characters dropped", strings.Repeat("a", 41), ""},
		{"domain dropped", "Doomerang at evil.example", ""},
		{"link dropped", "https://evil", ""},
		{"mail address dropped", "me@evil", ""},
		{"emoji dropped", "Süper Güme 🎮", ""},
		{"newline dropped", "Evil\nGame", ""},
		{"carriage return dropped", "Evil\rBcc: x", ""},
		{"tab dropped", "Evil\tGame", ""},
		{"no-break space dropped", "Evil\u00a0Game", ""},
		{"direction override dropped", "\u202eemag", ""},
		{"invalid UTF-8 dropped", "Game\xff", ""},
		{"spaces only dropped", "   ", ""},
		{"empty dropped", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MailSafeName(tc.in))
		})
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPlayerInviterSend_should_log_the_domain_and_not_the_address_without_a_mailer(t *testing.T) {
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	(&PlayerInviter{}).send(context.Background(), PlayerInvite{ID: 42, Email: "secret.person@example.org"}, inviteMail{}, 1)

	out := buf.String()
	assert.Contains(t, out, "invite_id=42")
	assert.Contains(t, out, "domain=example.org")
	assert.NotContains(t, out, "secret.person")
}

func TestEmailDomain(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain address", "a@example.org", "example.org"},
		{"at sign in the local part", "a@b@example.org", "example.org"},
		{"quoted local part with at sign", `"x@y"@example.org`, "example.org"},
		{"no at sign", "nodomain", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, emailDomain(tc.in))
		})
	}
}
