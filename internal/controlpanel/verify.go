package controlpanel

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/signedcookie"
	"github.com/automoto/gg-scale/internal/verifycode"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	verifyPendingCookieName = "ggscale_control_panel_verify"
	verifyPendingTTL        = 30 * time.Minute
	verifyCodeSubject       = "Your GG Scale verification code"
)

var (
	errBadVerifyCode        = errors.New("control panel: bad verify code")
	errVerifyExpired        = errors.New("control panel: verify code expired")
	errVerifyLocked         = errors.New("control panel: verify attempts exhausted")
	errVerifyResendTooSoon  = errors.New("control panel: resend too soon")
	errAlreadyVerified      = errors.New("control panel: account already verified")
	errVerifyAccountLocked  = errors.New("control panel: account locked after too many verification attempts")
	errVerificationDelivery = errors.New("control panel: verification email delivery failed")
)

// VerifyView is the data rendered by the verification code page.
type VerifyView struct {
	Email   string
	Error   string
	Message string
}

// verifyPendingPayload is the user ID stored in the verify-pending cookie.
// We sign it with the shared email-verification key so a stolen cookie can't
// grant verification of a different user. ExpiresAt is a server-
// checked Unix-seconds expiry: the cookie's own MaxAge is client-controlled
// and not trusted.
type verifyPendingPayload struct {
	UserID    int64
	Email     string
	ExpiresAt int64
}

func (h *Handler) setVerifyPendingCookie(w http.ResponseWriter, p verifyPendingPayload) {
	if p.ExpiresAt == 0 {
		p.ExpiresAt = h.now().Add(verifyPendingTTL).Unix()
	}
	value := encodeVerifyCookie(p, h.verifyCookieKey())
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     verifyPendingCookieName,
		Value:    value,
		Path:     pathControlPanel,
		MaxAge:   int(verifyPendingTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *Handler) clearVerifyPendingCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     verifyPendingCookieName,
		Value:    "",
		Path:     pathControlPanel,
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *Handler) verifyPendingFromCookie(r *http.Request) (verifyPendingPayload, bool) {
	c, err := r.Cookie(verifyPendingCookieName)
	if err != nil {
		return verifyPendingPayload{}, false
	}
	p, ok := decodeVerifyCookie(c.Value, h.verifyCookieKey())
	if !ok {
		return verifyPendingPayload{}, false
	}
	// MaxAge is advisory (client-controlled); enforce the server-checked
	// expiry baked into the signed payload.
	if p.ExpiresAt > 0 && h.now().Unix() > p.ExpiresAt {
		return verifyPendingPayload{}, false
	}
	return p, true
}

// verifyCookieKey returns the shared HMAC key for the verify-pending cookie.
func (h *Handler) verifyCookieKey() []byte {
	return h.verifySigningKey
}

func encodeVerifyCookie(p verifyPendingPayload, key []byte) string {
	payload := fmt.Sprintf("%d:%d:%s", p.UserID, p.ExpiresAt, p.Email)
	return signedcookie.Sign(key, []byte(payload))
}

func decodeVerifyCookie(raw string, key []byte) (verifyPendingPayload, bool) {
	payload, ok := signedcookie.Open(key, raw)
	if !ok {
		return verifyPendingPayload{}, false
	}
	// payload layout: userID:expiresAtUnix:email
	idRaw, rest, ok := strings.Cut(string(payload), ":")
	if !ok {
		return verifyPendingPayload{}, false
	}
	expRaw, email, ok := strings.Cut(rest, ":")
	if !ok {
		return verifyPendingPayload{}, false
	}
	id, err := strconv.ParseInt(idRaw, 10, 64)
	if err != nil {
		return verifyPendingPayload{}, false
	}
	exp, err := strconv.ParseInt(expRaw, 10, 64)
	if err != nil {
		return verifyPendingPayload{}, false
	}
	return verifyPendingPayload{UserID: id, ExpiresAt: exp, Email: email}, true
}

// startVerification mints a fresh 8-digit code, persists it, and emails
// it. Caller has already validated the user's password.
func (h *Handler) startVerification(ctx context.Context, userID int64, email string) error {
	state, err := h.fetchControlPanelVerifyState(ctx, userID)
	if err != nil {
		return err
	}
	if state.EmailVerificationLockedUntil.Valid && verifycode.AccountLocked(state.EmailVerificationLockedUntil.Time, h.now()) {
		// Lifetime lockout blocks resend too — otherwise an attacker
		// loops fresh codes around the per-code attempts cap forever.
		return errVerifyAccountLocked
	}
	if !verifycode.CanResend(state.EmailVerificationLastSentAt.Time, h.now()) {
		return errVerifyResendTooSoon
	}
	code, err := verifycode.GenerateCode()
	if err != nil {
		return fmt.Errorf("verify code: %w", err)
	}
	salt, err := verifycode.NewSalt()
	if err != nil {
		return fmt.Errorf("verify salt: %w", err)
	}
	codeHash := verifycode.HashCode(h.verifySigningKey, salt, code)
	expiresAt := h.now().Add(verifycode.CodeTTL)
	err = h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).SetControlPanelUserVerificationCode(ctx, sqlcgen.SetControlPanelUserVerificationCodeParams{
			ID:        userID,
			CodeHash:  codeHash,
			CodeSalt:  salt,
			ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
		})
	})
	if err != nil {
		return err
	}
	if h.mailer != nil && h.cfg.MailFrom != "" {
		if sendErr := h.mailer.Send(ctx, mailer.Message{
			From:    h.cfg.MailFrom,
			To:      []string{email},
			Subject: verifyCodeSubject,
			Body:    fmt.Sprintf("Your GG Scale verification code is %s (valid 15 minutes).", code),
		}); sendErr != nil {
			restoreErr := h.restoreControlPanelVerification(ctx, state, codeHash)
			deliveryErr := fmt.Errorf("%w: %v", errVerificationDelivery, sendErr)
			if restoreErr != nil {
				return errors.Join(deliveryErr, fmt.Errorf("restore verification state: %w", restoreErr))
			}
			return deliveryErr
		}
	}
	return nil
}

func (h *Handler) restoreControlPanelVerification(ctx context.Context, state sqlcgen.GetControlPanelUserVerificationStateRow, expectedCodeHash []byte) error {
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).RestoreControlPanelUserVerificationCode(ctx, sqlcgen.RestoreControlPanelUserVerificationCodeParams{
			PreviousCodeHash:   state.EmailVerificationCodeHash,
			PreviousCodeSalt:   state.EmailVerificationSalt,
			PreviousExpiresAt:  state.EmailVerificationExpiresAt,
			PreviousAttempts:   state.EmailVerificationAttempts,
			PreviousLastSentAt: state.EmailVerificationLastSentAt,
			ID:                 state.ID,
			ExpectedCodeHash:   expectedCodeHash,
		})
	})
}

func verificationDeliveryUnavailable(w http.ResponseWriter) {
	http.Error(w, "verification email is temporarily unavailable; try again", http.StatusServiceUnavailable)
}

func (h *Handler) fetchControlPanelVerifyState(ctx context.Context, userID int64) (sqlcgen.GetControlPanelUserVerificationStateRow, error) {
	var row sqlcgen.GetControlPanelUserVerificationStateRow
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var err error
		row, err = sqlcgen.New(tx).GetControlPanelUserVerificationState(ctx, userID)
		return err
	})
	return row, err
}

func (h *Handler) confirmVerification(ctx context.Context, userID int64, code string) error {
	state, err := h.fetchControlPanelVerifyState(ctx, userID)
	if err != nil {
		return err
	}
	if state.EmailVerifiedAt.Valid {
		return errAlreadyVerified
	}
	if state.EmailVerificationLockedUntil.Valid && verifycode.AccountLocked(state.EmailVerificationLockedUntil.Time, h.now()) {
		return errVerifyAccountLocked
	}
	if verifycode.Expired(state.EmailVerificationExpiresAt.Time, h.now()) {
		return errVerifyExpired
	}
	if len(state.EmailVerificationSalt) == 0 || len(state.EmailVerificationCodeHash) == 0 {
		return errVerifyExpired
	}
	if state.EmailVerificationLockedUntil.Valid {
		// The lock has ended: restart the lifetime budget, or the reserve
		// below sets the lock again on the old count.
		if cerr := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
			return sqlcgen.New(tx).ClearControlPanelUserVerificationLock(ctx, userID)
		}); cerr != nil {
			return cerr
		}
	}
	// Reserve the attempt atomically. Two parallel wrong codes used to both
	// read attempts < cap and both proceed; this query folds the check into
	// the same UPDATE so only one passes when the cap would otherwise be
	// crossed. Zero rows → already at cap.
	var reserved sqlcgen.ReserveControlPanelVerifyAttemptRow
	resErr := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		reserved, qerr = sqlcgen.New(tx).ReserveControlPanelVerifyAttempt(ctx, sqlcgen.ReserveControlPanelVerifyAttemptParams{
			ID:          userID,
			MaxAttempts: int32(verifycode.MaxAttempts),
		})
		return qerr
	})
	if errors.Is(resErr, pgx.ErrNoRows) {
		return errVerifyLocked
	}
	if resErr != nil {
		return resErr
	}
	// Lifetime cap survives /resend (which only resets the per-code
	// counter). Reaching it locks the account for LockoutDuration so an
	// attacker can't loop resend → 5 attempts → resend → … forever.
	if verifycode.LifetimeExhausted(int(reserved.EmailVerificationLifetimeAttempts)) {
		lockedUntil := pgtype.Timestamptz{Time: h.now().Add(verifycode.LockoutDuration), Valid: true}
		_ = h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
			return sqlcgen.New(tx).LockControlPanelUserVerification(ctx, sqlcgen.LockControlPanelUserVerificationParams{
				ID: userID, LockedUntil: lockedUntil,
			})
		})
		return errVerifyAccountLocked
	}
	expected := verifycode.HashCode(h.verifySigningKey, state.EmailVerificationSalt, code)
	if subtle.ConstantTimeCompare(expected, state.EmailVerificationCodeHash) != 1 {
		return errBadVerifyCode
	}
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).MarkControlPanelUserVerified(ctx, userID)
	})
}

func (h *Handler) verifyPage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.verifyPendingFromCookie(r)
	if !ok {
		http.Redirect(w, r, pathControlPanelLogin, http.StatusSeeOther)
		return
	}
	webutil.Render(r, w, VerifyPage(VerifyView{Email: p.Email, Message: flashMessage(r)}))
}

func (h *Handler) verifyHandler(w http.ResponseWriter, r *http.Request) {
	if !webutil.ParseForm(w, r) {
		return
	}
	p, ok := h.verifyPendingFromCookie(r)
	if !ok {
		http.Redirect(w, r, pathControlPanelLogin, http.StatusSeeOther)
		return
	}
	code := strings.TrimSpace(r.Form.Get("code"))
	if !verifycode.ValidFormat(code) {
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, VerifyPage(VerifyView{Email: p.Email, Error: "Enter the 8-digit code from your email."}))
		return
	}
	err := h.confirmVerification(r.Context(), p.UserID, code)
	switch {
	case errors.Is(err, errBadVerifyCode), errors.Is(err, errVerifyExpired):
		h.metrics.Verification(observability.VerifyInvalid)
	case errors.Is(err, errVerifyLocked), errors.Is(err, errVerifyAccountLocked):
		h.metrics.Verification(observability.VerifyThrottled)
	case err == nil:
		h.metrics.Verification(observability.VerifyOK)
	}
	switch {
	case errors.Is(err, errAlreadyVerified):
		// Account already verified — do not issue a session from the verify
		// path. Send the user to login instead so they re-authenticate with
		// a password.
		h.clearVerifyPendingCookie(w)
		http.Redirect(w, r, "/v1/control-panel/login", http.StatusSeeOther)
		return
	case errors.Is(err, errBadVerifyCode):
		webutil.RenderStatus(r, w, http.StatusUnauthorized, VerifyPage(VerifyView{Email: p.Email, Error: "That code is incorrect. Try again."}))
		return
	case errors.Is(err, errVerifyExpired):
		webutil.RenderStatus(r, w, http.StatusGone, VerifyPage(VerifyView{Email: p.Email, Error: "That code has expired. Request a new one."}))
		return
	case errors.Is(err, errVerifyLocked):
		webutil.RenderStatus(r, w, http.StatusTooManyRequests, VerifyPage(VerifyView{Email: p.Email, Error: "Too many attempts. Request a new code."}))
		return
	case errors.Is(err, errVerifyAccountLocked):
		webutil.RenderStatus(r, w, http.StatusTooManyRequests, VerifyPage(VerifyView{Email: p.Email, Error: "This account is locked after too many verification attempts. Contact support to unlock."}))
		return
	case err != nil:
		slog.ErrorContext(r.Context(), "control panel verify confirm", "err", err)
		http.Error(w, "verification error", http.StatusInternalServerError)
		return
	}

	// Verified — clear the verify-pending cookie and finish the login
	// through the shared gate so a 2FA-enabled account is still challenged.
	h.clearVerifyPendingCookie(w)
	h.finishLogin(w, r, controlPanelUser{ID: p.UserID, Email: p.Email})
}

func (h *Handler) verifyResendHandler(w http.ResponseWriter, r *http.Request) {
	if !webutil.ParseForm(w, r) {
		return
	}
	p, ok := h.verifyPendingFromCookie(r)
	if !ok {
		http.Redirect(w, r, pathControlPanelLogin, http.StatusSeeOther)
		return
	}
	err := h.startVerification(r.Context(), p.UserID, p.Email)
	switch {
	case errors.Is(err, errVerifyResendTooSoon):
		webutil.RenderStatus(r, w, http.StatusTooManyRequests, VerifyPage(VerifyView{Email: p.Email, Error: "Wait a minute between resends."}))
		return
	case errors.Is(err, errVerifyAccountLocked):
		webutil.RenderStatus(r, w, http.StatusTooManyRequests, VerifyPage(VerifyView{Email: p.Email, Error: "This account is locked after too many verification attempts. Contact support to unlock."}))
		return
	case errors.Is(err, errVerificationDelivery):
		slog.ErrorContext(r.Context(), "control panel verify resend delivery", "err", err)
		verificationDeliveryUnavailable(w)
		return
	case err != nil:
		slog.ErrorContext(r.Context(), "control panel verify resend", "err", err)
		http.Error(w, "resend error", http.StatusInternalServerError)
		return
	}
	redirectFlash(w, r, "/v1/control-panel/verify", flashVerifyCodeSent)
}
