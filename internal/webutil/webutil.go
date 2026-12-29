// Package webutil holds the small HTTP helpers shared by every
// server-rendered surface in ggscale: the operator control panel, the
// player-facing site, and the JSON auth handlers in internal/httpapi.
//
// Each of those used to carry private copies of these helpers. Keeping
// one copy here means a fix (e.g. tightening IsUniqueViolation's
// errors.As path) lands once, not three times.
package webutil

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-h/templ"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// BcryptCost is the work factor every ggscale password hash uses.
	// 12 ≈ 250ms on modern hardware — a deliberate per-attempt floor.
	BcryptCost = 12

	// PasswordResetTTL bounds how long a forgot-password link stays valid,
	// for both the control panel and player-account flows.
	PasswordResetTTL = time.Hour

	// MaxFormBodyBytes caps the body size for HTML form POSTs.
	MaxFormBodyBytes = 1048576

	controlPanelCSP = "default-src 'self'; script-src 'self'; script-src-attr 'none'; style-src 'self'; style-src-attr 'none'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; object-src 'none'"
	playerCSP       = "default-src 'none'; script-src 'none'; script-src-attr 'none'; style-src 'self'; style-src-attr 'none'; img-src 'self' data:; font-src 'self'; connect-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; object-src 'none'"
)

// SecurityHeaders sets browser-protection headers for the authenticated
// control panel. ControlPanel JS/CSS must be served as first-party static assets.
func SecurityHeaders(next http.Handler) http.Handler {
	return securityHeadersWithCSP(controlPanelCSP, next)
}

// PlayerSecurityHeaders sets a stricter policy for player-facing forms. They
// load first-party stylesheets (Pico + the shared sheet from /v1/assets, with
// their fonts and data: SVG backgrounds) but everything else — script, frames,
// media, connections — stays blocked by default-src 'none'.
func PlayerSecurityHeaders(next http.Handler) http.Handler {
	return securityHeadersWithCSP(playerCSP, next)
}

// SecurityHeadersWithFormActions is SecurityHeaders with extra origins that a
// form POST can redirect to. Chromium applies form-action to the redirects
// that follow a form submission, so a sign-in form that ends at an identity
// provider needs the provider's origin here. No other directive changes.
func SecurityHeadersWithFormActions(origins ...string) func(http.Handler) http.Handler {
	csp := withFormActions(controlPanelCSP, origins)
	return func(next http.Handler) http.Handler { return securityHeadersWithCSP(csp, next) }
}

// PlayerSecurityHeadersWithFormActions is the player-site variant of
// SecurityHeadersWithFormActions.
func PlayerSecurityHeadersWithFormActions(origins ...string) func(http.Handler) http.Handler {
	csp := withFormActions(playerCSP, origins)
	return func(next http.Handler) http.Handler { return securityHeadersWithCSP(csp, next) }
}

func withFormActions(csp string, origins []string) string {
	if len(origins) == 0 {
		return csp
	}
	const self = "form-action 'self'"
	return strings.Replace(csp, self, self+" "+strings.Join(origins, " "), 1)
}

func securityHeadersWithCSP(csp string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// ParseForm parses an HTML form body capped at MaxFormBodyBytes. On
// failure it has already written the response; callers should return.
func ParseForm(w http.ResponseWriter, r *http.Request) bool {
	if r.Form != nil {
		return true
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxFormBodyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return false
	}
	return true
}

// NoStore keeps a page that shows a secret once (a key, token, 2FA secret or
// backup codes) out of every browser cache. Call it before WriteHeader.
func NoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

// Render writes a templ component as text/html. On render error it
// slogs the underlying err and writes a 500.
func Render(r *http.Request, w http.ResponseWriter, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := c.Render(r.Context(), w); err != nil {
		slog.ErrorContext(r.Context(), "render failed", "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
	}
}

// RenderStatus sets the HTML content type, then the status, then renders. The
// content type must come first: headers set after WriteHeader are ignored. A
// 200 goes through Render, so a render error can still answer 500.
func RenderStatus(r *http.Request, w http.ResponseWriter, status int, c templ.Component) {
	if status == http.StatusOK {
		Render(r, w, c)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := c.Render(r.Context(), w); err != nil {
		slog.ErrorContext(r.Context(), "render failed", "err", err)
	}
}

// SignOutTimeout limits the write that ends a session.
const SignOutTimeout = 10 * time.Second

// SignOutFailed answers a sign-out whose session is still live. The caller
// keeps the session cookie, so the person can try again.
func SignOutFailed(w http.ResponseWriter, msg string, err error) {
	slog.Error(msg, "error", err)
	http.Error(w, "You are still signed in, because of a server problem. Go back and sign out again.", http.StatusServiceUnavailable)
}

// InternalError slogs the underlying err and writes a generic 500 so
// internals are not leaked to the user. A person who lost the right during the
// request gets a 403: that is no error of the server.
func InternalError(w http.ResponseWriter, msg string, err error) {
	if errors.Is(err, db.ErrAccessEnded) {
		http.Error(w, "Your access ended. Sign in again.", http.StatusForbidden)
		return
	}
	slog.Error(msg, "error", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// ValidText reports whether s is valid UTF-8 with no NUL byte. Postgres
// refuses other text values.
func ValidText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// Unicode text direction and line break characters. They change the display
// order or the layout of the text around them, so a label that holds one can
// spoof its neighbors.
const (
	arabicLetterMark    = '\u061C'
	leftToRightMark     = '\u200E'
	rightToLeftMark     = '\u200F'
	lineSeparator       = '\u2028'
	paragraphSeparator  = '\u2029'
	leftToRightEmbed    = '\u202A' // through rightToLeftOverride
	rightToLeftOverride = '\u202E'
	leftToRightIsolate  = '\u2066' // through popDirectionalIsolate
	popDirIsolate       = '\u2069'
)

// IsBidiControl reports whether r is a Unicode bidirectional format
// character or a line or paragraph separator.
func IsBidiControl(r rune) bool {
	return r == arabicLetterMark || r == leftToRightMark || r == rightToLeftMark ||
		r == lineSeparator || r == paragraphSeparator ||
		(r >= leftToRightEmbed && r <= rightToLeftOverride) ||
		(r >= leftToRightIsolate && r <= popDirIsolate)
}

// IsUniqueViolation reports whether err is (or wraps) a Postgres 23505
// unique-violation. The substring fallback covers errors wrapped via
// %w by code paths that don't preserve the *pgconn.PgError type.
func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return strings.Contains(err.Error(), "23505")
}

// UniqueViolationConstraint returns the violated unique constraint's name, or
// "" when err is not a unique violation. Lets a handler that writes several
// uniquely-indexed columns in one transaction report the right conflict.
func UniqueViolationConstraint(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return pgErr.ConstraintName
	}
	return ""
}

// RandomCode returns n uniformly random characters from alphabet, for short
// human-shareable codes (join codes, friend codes).
func RandomCode(alphabet string, n int) (string, error) {
	b := make([]byte, n)
	for i := range b {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		b[i] = alphabet[idx.Int64()]
	}
	return string(b), nil
}

// RandomHex returns prefix + hex(nbytes random bytes), suitable for
// opaque tokens like refresh tokens and external IDs.
func RandomHex(prefix string, nbytes int) (string, error) {
	buf := make([]byte, nbytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

// AllowTurnstile lets the Cloudflare Turnstile widget load on a form page. It
// edits the CSP set by the outer security-headers middleware, so mount it
// inside that one. When enabled is false the header stays as it is.
func AllowTurnstile(enabled bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if !enabled {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if csp := w.Header().Get("Content-Security-Policy"); csp != "" {
				csp = strings.Replace(csp, "script-src 'none'", "script-src "+turnstile.Origin, 1)
				csp = strings.Replace(csp, "script-src 'self'", "script-src 'self' "+turnstile.Origin, 1)
				w.Header().Set("Content-Security-Policy", csp+"; frame-src "+turnstile.Origin)
			}
			next.ServeHTTP(w, r)
		})
	}
}
