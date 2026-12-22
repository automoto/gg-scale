// Package verifycode provides the shared primitives for 8-digit email
// verification codes used by both the operator control panel and the
// player-facing player flow:
//
//   - 8-digit numeric code generation
//   - per-user salt + HMAC-SHA256 under a server key (a database read
//     alone does not give the code from the small 10^8 code space)
//   - expiry / attempt / resend-cooldown checks
//
// Invite-link codes use a longer URL-safe random value and an unkeyed
// lookup hash.
package verifycode

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math/big"
	"strings"
	"time"
)

const (
	// CodeLength is the number of digits in an email code.
	CodeLength = 8

	// CodeTTL is the lifetime of an email code.
	CodeTTL = 15 * time.Minute

	// InviteTTL is the lifetime of an invitation link's URL-safe code.
	InviteTTL = 3 * 24 * time.Hour

	// ResendCooldown caps how often a new code can be sent to the same address.
	ResendCooldown = 1 * time.Minute

	// MaxAttempts is the number of wrong code submissions before the code
	// is invalidated and the user has to request a new one.
	MaxAttempts = 5

	// MaxLifetimeAttempts is the per-account cap that survives /resend.
	// Without this, an attacker could mint a fresh code each minute and
	// keep burning the MaxAttempts budget forever; this counter only
	// resets on successful verification.
	MaxLifetimeAttempts = 20

	// LockoutDuration is how long an account stays locked after hitting
	// MaxLifetimeAttempts. Operator support unlocks earlier by clearing
	// the column.
	LockoutDuration = 24 * time.Hour

	saltBytes       = 16
	inviteCodeBytes = 24
)

// codeSpace is the number of email codes: 10 to the power of CodeLength.
var codeSpace = new(big.Int).Exp(big.NewInt(10), big.NewInt(CodeLength), nil)

// GenerateCode returns a new email code: CodeLength digits, with leading
// zeros. rand.Int gives each of the 100,000,000 values the same chance.
func GenerateCode() (string, error) {
	n, err := rand.Int(rand.Reader, codeSpace)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%0*d", CodeLength, n), nil
}

// ValidFormat reports whether code has the form of an email code: exactly
// CodeLength ASCII digits. A code in another form cannot be correct, so the
// caller refuses it and spends no attempt.
func ValidFormat(code string) bool {
	return len(code) == CodeLength && strings.Trim(code, "0123456789") == ""
}

// GenerateInviteCode returns a URL-safe random string suitable for an
// invitation magic link.
func GenerateInviteCode() (string, error) {
	buf := make([]byte, inviteCodeBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// NewSalt returns a random per-user salt for code hashing.
func NewSalt() ([]byte, error) {
	buf := make([]byte, saltBytes)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// HashToken returns SHA-256(":" || token), the lookup hash of a random
// invite or sign-up link code. These codes are long random values, so a fast
// unkeyed hash is enough.
func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(":" + token))
	return sum[:]
}

// HashCode returns HMAC-SHA256(salt || ":" || code) under a key derived from
// the email verification signing key. An 8-digit code has only 10^8 values, so
// an unkeyed hash in a stored row gives the code in seconds. With the key, a
// database read alone does not.
func HashCode(signingKey, salt []byte, code string) []byte {
	derive := hmac.New(sha256.New, signingKey)
	derive.Write([]byte("ggscale verify code"))
	mac := hmac.New(sha256.New, derive.Sum(nil))
	mac.Write(salt)
	mac.Write([]byte(":"))
	mac.Write([]byte(code))
	return mac.Sum(nil)
}

// CanResend reports whether enough time has elapsed since the last send
// to allow another one.
func CanResend(lastSent, now time.Time) bool {
	if lastSent.IsZero() {
		return true
	}
	return now.Sub(lastSent) >= ResendCooldown
}

// Expired reports whether the code's expiry has passed (or was never set).
func Expired(expiresAt, now time.Time) bool {
	if expiresAt.IsZero() {
		return true
	}
	return !expiresAt.After(now)
}

// AttemptsExhausted reports whether the attempt counter has reached
// MaxAttempts.
func AttemptsExhausted(attempts int) bool {
	return attempts >= MaxAttempts
}

// LifetimeExhausted reports whether the lifetime attempt counter has
// reached MaxLifetimeAttempts — the account is locked at this point.
func LifetimeExhausted(attempts int) bool {
	return attempts >= MaxLifetimeAttempts
}

// AccountLocked reports whether lockedUntil is in the future.
func AccountLocked(lockedUntil, now time.Time) bool {
	if lockedUntil.IsZero() {
		return false
	}
	return lockedUntil.After(now)
}
