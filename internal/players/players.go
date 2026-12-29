// Package players implements the server-rendered, player-facing site.
// Identity is the global player account under /v1/players/account/...
// (signup / verify / login / friends / account home). The per-project
// /v1/players/p/{projectID}/... prefix now carries only invite acceptance,
// which links the invitee to their global account; the old per-project
// email/password web auth was superseded by the account flow and removed.
package players

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/signedcookie"
	"github.com/automoto/gg-scale/internal/sso"
	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/verifycode"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	sessionTTL        = 30 * 24 * time.Hour
	sessionCookieName = "ggscale_player_session"
	verifyCookieName  = "ggscale_player_verify"
	verifySubject     = "Your GG Scale verification code"
	// verifyBodyTmpl says where to type the code, so that a person can tell it
	// from the code mail of a game.
	verifyBodyTmpl = "Your GG Scale verification code is %s (valid 15 minutes). Type it only on the GG Scale player website. Do not type it in a game, and do not give it to anyone."
	// verifyAgainBodyTmpl is for a second sign-up before the first code was used.
	verifyAgainBodyTmpl     = "You already signed up with this email. Log in with the password of your first sign-up on the GG Scale player website, or reset the password there. Then type the code: your GG Scale verification code is %s (valid 15 minutes). If this was not you, ignore this mail. Do not type the code in a game, and do not give it to anyone."
	minPlayerPasswordLength = 8
	maxPlayerPasswordBytes  = 72
)

// bcryptCost is webutil.BcryptCost, re-bound locally so call sites stay
// untouched after the helper extraction.
const bcryptCost = webutil.BcryptCost

// Config controls player site mounting and cookie behavior.
type Config struct {
	Mount        bool
	CookieSecure bool
	// BaseURL is the externally-visible origin (scheme + host) prepended to
	// links in player-account emails (password reset). Empty means "use a
	// relative path" — fine for dev but not for production.
	BaseURL string
	// DeleteGracePeriod is how long a requested player deletion stays
	// cancellable before the purge sweep hard-deletes the data; 0 uses the
	// compiled fallback (30 days).
	DeleteGracePeriod time.Duration
	// SSOProviders are the sign-in providers that are on, by name. Empty
	// means single sign-on is off and no provider button renders.
	SSOProviders map[string]sso.Provider
	// SignupDisabled refuses new accounts from the signup form and from a
	// first single sign-on.
	SignupDisabled bool
}

// Enabled reports whether the player site should be mounted.
func (c Config) Enabled() bool { return c.Mount }

// Deps groups everything players.New needs.
type Deps struct {
	Pool *db.Pool
	// TenantWrites limits the transactions that lock the row of one tenant.
	// nil = no limit (unit tests).
	TenantWrites *db.TxLimit
	Mailer       mailer.Mailer
	MailFrom     string
	Config       Config
	// Limiter and Registry may be nil — typically only in unit tests.
	// When nil the per-IP auth rate limiter is skipped; production
	// callers always supply both.
	Limiter ratelimit.Limiter
	// ProxyTrust resolves the real client IP for the per-IP auth limiter when
	// behind a trusted reverse proxy. nil = RemoteAddr only.
	ProxyTrust *ratelimit.ProxyTrust
	Registry   prometheus.Registerer
	// SessionEpochCache (may be nil) is this process's player epoch cache. An
	// epoch bump drops the player from it once the write commits.
	SessionEpochCache *playerauth.CachedEpochValidator
	// Metrics carries the business counters. nil is a no-op (unit tests).
	Metrics *observability.Metrics
	// TwoFactor encrypts TOTP secrets and signs the 2FA pending cookie.
	// nil = 2FA enrollment unavailable; already-enrolled logins fail closed.
	TwoFactor *twofactor.Cipher
	// VerifySigningKey signs short-lived email-verification cookies. Startup
	// supplies the same key to the player site and control panel.
	VerifySigningKey []byte
	// EnqueuePasswordReset inserts the durable forgot-password delivery job.
	// nil = no job queue; the handler falls back to in-process delivery.
	EnqueuePasswordReset func(ctx context.Context, email string) error
	// Turnstile checks the human-check token on signup, forgot-password and login.
	// nil = off.
	Turnstile *turnstile.Verifier
}

// Handler owns player UI HTTP routes.
type Handler struct {
	pool          *db.Pool
	tenantWrites  *db.TxLimit
	accountWrites *db.TxLimit
	mailer        mailer.Mailer
	mailFrom      string
	cfg           Config
	now           func() time.Time
	metrics       *observability.Metrics
	epochCache    *playerauth.CachedEpochValidator
	// verifySigningKey signs the short-lived verify-pending cookie and is shared
	// across processes and the control panel.
	verifySigningKey     []byte
	twoFactor            *twofactor.Cipher
	enqueuePasswordReset func(ctx context.Context, email string) error
	sso                  *sso.Flow
	turnstile            *turnstile.Verifier
	proxyTrust           *ratelimit.ProxyTrust
}

// New builds the player UI router.
func New(d Deps) http.Handler {
	h := newHandler(d)
	humanCheck := webutil.AllowTurnstile(d.Turnstile.Key() != "")

	r := chi.NewRouter()
	r.Use(webutil.PlayerSecurityHeadersWithFormActions(h.sso.Origins()...))
	r.Use(webutil.CrossOriginProtection(d.Config.BaseURL))

	// Global player-account routes (project-agnostic) — the platform-wide
	// account identity: signup / login / verify / friends / account home.
	r.Route("/account", func(r chi.Router) {
		r.Use(webutil.CSRFCookie(webutil.CSRFConfig{
			Path:     "/v1/players",
			Secure:   d.Config.CookieSecure,
			SameSite: http.SameSiteLaxMode,
		}))
		r.Use(webutil.RequireCSRF)
		// The per-IP auth bucket covers only requests that carry a
		// credential, code or token. Pages and other signed-in actions do
		// not spend from it, so a player can browse their account freely.
		r.Group(func(r chi.Router) {
			if d.Limiter != nil {
				r.Use(ratelimit.NewIPLimiter(d.Limiter, ratelimit.AuthIPRate, ratelimit.AuthIPBurst, d.ProxyTrust, d.Registry))
			}
			r.With(humanCheck).Post("/login", h.accountLogin)
			r.Post("/login/2fa", h.accountTwoFactorChallenge)
			r.With(humanCheck).Post("/signup", h.accountSignup)
			r.Post("/verify", h.accountVerify)
			r.Post("/verify/resend", h.accountVerifyResend)
			r.With(humanCheck).Post("/forgot-password", h.accountForgotPassword)
			r.Post("/reset-password", h.accountResetPassword)
			r.Post("/sso/{provider}/start", h.accountSSOStart)
			r.With(h.guardAccountWrites).Post("/sso/{provider}/link", h.accountSSOLink)
			r.With(h.guardAccountWrites).Post("/sso/{provider}/unlink", h.accountSSOUnlink)
			r.With(humanCheck).Get("/sso/{provider}/callback", h.accountSSOCallback)
			r.With(h.guardAccountWrites).Post("/2fa/setup", h.accountTwoFactorSetup)
			r.With(h.guardAccountWrites).Post("/2fa/confirm", h.accountTwoFactorConfirm)
			r.With(h.guardAccountWrites).Post("/2fa/disable", h.accountTwoFactorDisable)
			r.With(h.guardAccountWrites).Post("/2fa/backup-codes", h.accountTwoFactorBackupCodes)
		})
		r.Get("/", h.accountHomePage)
		r.Get("/projects/{playerID}/unlink", h.accountProjectUnlinkPage)
		r.With(h.guardAccountWrites).Post("/projects/{playerID}/unlink", h.accountProjectUnlink)
		r.Get("/projects/{playerID}/delete", h.accountProjectDeletePage)
		r.With(h.guardAccountWrites).Post("/projects/{playerID}/delete", h.accountProjectDelete)
		r.With(h.guardAccountWrites).Post("/projects/{playerID}/delete/cancel", h.accountProjectDeleteCancel)
		r.Get("/remote-addrs", h.accountRemoteAddrListPage)
		r.Get("/remote-addrs/new", h.accountRemoteAddrNewPage)
		r.With(h.guardAccountWrites).Post("/remote-addrs", h.accountRemoteAddrCreate)
		r.Get("/remote-addrs/{slot}/edit", h.accountRemoteAddrEditPage)
		r.With(h.guardAccountWrites).Post("/remote-addrs/{slot}", h.accountRemoteAddrUpdateSlot)
		r.Get("/remote-addrs/{slot}/delete", h.accountRemoteAddrDeletePage)
		r.With(h.guardAccountWrites).Post("/remote-addrs/{slot}/delete", h.accountRemoteAddrDelete)
		r.Get("/friends", h.friendsPage)
		r.With(h.guardAccountWrites).Post("/friends/request", h.friendRequest)
		r.With(h.guardAccountWrites).Post("/friends/{accountID}/accept", h.friendAction("accept"))
		r.With(h.guardAccountWrites).Post("/friends/{accountID}/reject", h.friendAction("reject"))
		r.With(h.guardAccountWrites).Post("/friends/{accountID}/unfriend", h.friendAction("unfriend"))
		r.With(h.guardAccountWrites).Post("/friends/{accountID}/block", h.friendAction("block"))
		r.With(h.guardAccountWrites).Post("/friends/{accountID}/unblock", h.friendAction("unblock"))
		r.With(humanCheck).Get("/login", h.accountLoginPage)
		r.With(humanCheck).Get("/forgot-password", h.accountForgotPasswordPage)
		r.Get("/reset-password", h.accountResetPasswordPage)
		r.Get("/login/2fa", h.accountTwoFactorChallengePage)
		r.Get("/2fa", h.accountTwoFactorPage)
		r.With(humanCheck).Get("/signup", h.accountSignupPage)
		r.Get("/verify", h.accountVerifyPage)
		r.Post("/logout", h.accountLogout)
	})

	r.Route("/p/{projectID}", func(r chi.Router) {
		// Anonymous-form CSRF (double-submit cookie). The player site has
		// no session before login/verify, so the control panel's session-bound
		// CSRF token doesn't apply — RequireCSRF + CSRFCookie work
		// together: the cookie middleware mints a per-page nonce on GET,
		// templates render it as a hidden field, RequireCSRF enforces the
		// match on every mutating method.
		r.Use(webutil.CSRFCookie(webutil.CSRFConfig{
			Path:     "/v1/players",
			Secure:   d.Config.CookieSecure,
			SameSite: http.SameSiteLaxMode,
		}))
		r.Use(webutil.RequireCSRF)
		// The per-project email/password web auth (login/signup/verify/account)
		// was superseded by the global-account flow (/account/*) and removed.
		// Only the emailed-invite acceptance entry point remains here; it links
		// the invitee to their global account.
		r.Get("/invite/accept", h.inviteAcceptPage)
		r.Group(func(r chi.Router) {
			if d.Limiter != nil {
				r.Use(ratelimit.NewIPLimiter(d.Limiter, ratelimit.AuthIPRate, ratelimit.AuthIPBurst, d.ProxyTrust, d.Registry))
			}
			r.Post("/invite/accept", h.inviteAcceptHandler)
		})
	})
	return r
}

func newHandler(d Deps) *Handler {
	if len(d.VerifySigningKey) != verifycode.SigningKeySize {
		panic(fmt.Sprintf("players: email verify signing key has %d bytes, want %d", len(d.VerifySigningKey), verifycode.SigningKeySize))
	}
	h := &Handler{
		pool:                 d.Pool,
		tenantWrites:         d.TenantWrites,
		accountWrites:        db.NewTxLimit(1),
		mailer:               d.Mailer,
		mailFrom:             d.MailFrom,
		cfg:                  d.Config,
		now:                  time.Now,
		metrics:              d.Metrics,
		epochCache:           d.SessionEpochCache,
		verifySigningKey:     append([]byte(nil), d.VerifySigningKey...),
		twoFactor:            d.TwoFactor,
		enqueuePasswordReset: d.EnqueuePasswordReset,
		turnstile:            d.Turnstile,
		proxyTrust:           d.ProxyTrust,
	}
	h.sso = newAccountSSOFlow(h, d.Config.SSOProviders)
	return h
}

// csrf is shorthand for the CSRF token pulled off the request context by
// the CSRFCookie middleware. Every render site stamps it onto the view so
// the form's hidden _csrf field can be compared on the matching POST.
func (h *Handler) csrf(r *http.Request) string {
	return webutil.CSRFTokenFromContext(r.Context())
}

// verifyCookiePayload is the user ID + project ID + email parked while
// the player types the 8-digit code. Signed with the shared email-verification
// key so an attacker can't forge a payload for another user / project.
// ExpiresAt is a server-checked Unix-seconds expiry — the cookie MaxAge
// is client-controlled and not trusted.
type verifyCookiePayload struct {
	PlayerID  int64
	ProjectID int64
	ExpiresAt int64
	Email     string
	// AccountID is set only for the global-account verify cookie (a UUID
	// string); empty for the per-project player verify cookie.
	AccountID    string `json:",omitempty"`
	SessionEpoch int32  `json:",omitempty"`
}

// playerVerifyTTL is the lifetime of a verify-pending cookie. Mirrors the
// control panel ttl; baked into the signed cookie payload as a server-checked
// expiry so a cookie can't be replayed past it.
const playerVerifyTTL = 30 * time.Minute

// encodeVerifyCookie returns base64(payload) + "." + base64(HMAC-SHA256(key, payload)).
// The JSON payload binds the project and expiry without delimiter ambiguity.
func encodeVerifyCookie(p verifyCookiePayload, key []byte) string {
	payload, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	return signedcookie.Sign(key, payload)
}

func decodeVerifyCookie(raw string, key []byte) (verifyCookiePayload, bool) {
	payload, ok := signedcookie.Open(key, raw)
	if !ok {
		return verifyCookiePayload{}, false
	}
	var out verifyCookiePayload
	if err := json.Unmarshal(payload, &out); err != nil {
		return verifyCookiePayload{}, false
	}
	return out, true
}

var dummyPlayerBcryptHash = mustGenerateDummyPlayerHash()

func mustGenerateDummyPlayerHash() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("dummy-password-for-player-timing-equalisation"), bcryptCost)
	if err != nil {
		panic(err)
	}
	return h
}

func validPlayerPassword(password string) bool {
	return len(password) >= minPlayerPasswordLength && len(password) <= maxPlayerPasswordBytes
}

// Shared errors. Their string forms aren't user-facing — the handlers
// translate them to friendly messages.
var (
	errBadVerifyCode       = errors.New("players: bad verify code")
	errVerifyExpired       = errors.New("players: verify code expired")
	errVerifyLocked        = errors.New("players: verify attempts exhausted")
	errAlreadyVerified     = errors.New("players: account already verified")
	errVerifyAccountLocked = errors.New("players: account locked after too many verification attempts")
)

func parseProjectID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "projectID"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid project id", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func validEmail(s string) bool {
	_, err := webutil.ValidateEmail(s)
	return err == nil
}
