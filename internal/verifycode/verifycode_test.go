package verifycode

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateCode_should_return_8_ascii_digits(t *testing.T) {
	code, err := GenerateCode()

	require.NoError(t, err)
	assert.Regexp(t, `^[0-9]{8}$`, code)
}

func TestGenerateCode_should_return_a_code_in_the_valid_format(t *testing.T) {
	code, err := GenerateCode()

	require.NoError(t, err)
	assert.True(t, ValidFormat(code), "code %q", code)
}

// 1 code in 10 starts with a zero, so 2000 codes have one.
func TestGenerateCode_should_keep_leading_zeros(t *testing.T) {
	var withZero string
	for range 2000 {
		code, err := GenerateCode()
		require.NoError(t, err)
		if strings.HasPrefix(code, "0") {
			withZero = code
			break
		}
	}

	assert.Regexp(t, `^0[0-9]{7}$`, withZero)
}

// A code from a smaller set of values, filled with zeros to 8 digits, always
// starts with a zero.
func TestGenerateCode_should_use_the_first_digit(t *testing.T) {
	firstDigits := make(map[byte]struct{})
	for range 200 {
		code, err := GenerateCode()
		require.NoError(t, err)
		firstDigits[code[0]] = struct{}{}
	}

	assert.Greater(t, len(firstDigits), 1)
}

func TestValidFormat(t *testing.T) {
	tests := []struct {
		name string
		code string
		want bool
	}{
		{"should_accept_8_digits", "48291357", true},
		{"should_accept_leading_zeros", "00012345", true},
		{"should_refuse_6_digits", "123456", false},
		{"should_refuse_7_digits", "1234567", false},
		{"should_refuse_9_digits", "123456789", false},
		{"should_refuse_an_empty_code", "", false},
		{"should_refuse_letters", "1234abcd", false},
		{"should_refuse_a_space_between_digits", "1234 678", false},
		{"should_refuse_spaces_around_6_digits", " 123456 ", false},
		{"should_refuse_a_sign", "-1234567", false},
		{"should_refuse_full_width_digits", "１２３４５６７８", false},
		{"should_refuse_8_bytes_with_a_full_width_digit", "12345６", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ValidFormat(tc.code))
		})
	}
}

func TestGenerateCode_distribution(t *testing.T) {
	seen := make(map[string]struct{}, 200)
	for i := 0; i < 200; i++ {
		code, err := GenerateCode()
		require.NoError(t, err)
		seen[code] = struct{}{}
	}
	assert.Greater(t, len(seen), 190)
}

func TestGenerateInviteCode_urlsafe(t *testing.T) {
	c, err := GenerateInviteCode()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(c), 32)
	for _, r := range c {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_'
		assert.True(t, ok, "expected URL-safe char, got %q", c)
	}
}

func TestNewSalt_length(t *testing.T) {
	s, err := NewSalt()
	require.NoError(t, err)
	assert.Len(t, s, saltBytes)
}

func TestHashToken_should_match_the_stored_link_hash(t *testing.T) {
	want := sha256.Sum256([]byte(":abc"))

	assert.Equal(t, want[:], HashToken("abc"))
}

var testKey = []byte("0123456789abcdef0123456789abcdef")

func TestHashCode_should_be_deterministic(t *testing.T) {
	assert.Equal(t, HashCode(testKey, []byte("abc"), "12345678"), HashCode(testKey, []byte("abc"), "12345678"))
}

func TestHashCode_should_change_with_salt(t *testing.T) {
	assert.NotEqual(t, HashCode(testKey, []byte("a"), "12345678"), HashCode(testKey, []byte("b"), "12345678"))
}

func TestHashCode_should_change_with_code(t *testing.T) {
	assert.NotEqual(t, HashCode(testKey, []byte("abc"), "12345678"), HashCode(testKey, []byte("abc"), "87654321"))
}

func TestHashCode_should_change_with_key(t *testing.T) {
	other := []byte("fedcba9876543210fedcba9876543210")

	assert.NotEqual(t, HashCode(testKey, []byte("abc"), "12345678"), HashCode(other, []byte("abc"), "12345678"))
}

func TestHashCode_should_not_be_a_plain_hash(t *testing.T) {
	plain := sha256.Sum256([]byte("abc:12345678"))

	assert.NotEqual(t, plain[:], HashCode(testKey, []byte("abc"), "12345678"))
}

func TestCanResend(t *testing.T) {
	now := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		last  time.Time
		allow bool
	}{
		{"never_sent", time.Time{}, true},
		{"30s_ago", now.Add(-30 * time.Second), false},
		{"exactly_cooldown", now.Add(-ResendCooldown), true},
		{"2m_ago", now.Add(-2 * time.Minute), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.allow, CanResend(tc.last, now))
		})
	}
}

func TestExpired(t *testing.T) {
	now := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		expires time.Time
		want    bool
	}{
		{"future", now.Add(time.Minute), false},
		{"now", now, true},
		{"past", now.Add(-time.Second), true},
		{"zero", time.Time{}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Expired(tc.expires, now))
		})
	}
}

func TestAttemptsExhausted(t *testing.T) {
	tests := []struct {
		n    int
		want bool
	}{
		{0, false},
		{4, false},
		{5, true},
		{99, true},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, AttemptsExhausted(tc.n), "n=%d", tc.n)
	}
}

func TestLifetimeExhausted(t *testing.T) {
	tests := []struct {
		n    int
		want bool
	}{
		{0, false},
		{MaxLifetimeAttempts - 1, false},
		{MaxLifetimeAttempts, true},
		{MaxLifetimeAttempts + 1, true},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, LifetimeExhausted(tc.n), "n=%d", tc.n)
	}
}

func TestAccountLocked(t *testing.T) {
	now := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		lockedUntil time.Time
		want        bool
	}{
		{"zero", time.Time{}, false},
		{"past", now.Add(-time.Second), false},
		{"now", now, false},
		{"future", now.Add(time.Second), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AccountLocked(tc.lockedUntil, now))
		})
	}
}
