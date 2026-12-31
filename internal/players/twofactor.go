package players

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/pquerna/otp"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/twofactor"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	accountTwoFactorCookieName = "ggscale_account_2fa"
	accountTrustCookieName     = "ggscale_account_trust"
	accountChallengePath       = accountBasePath + "/login/2fa"
	accountTwoFactorPath       = accountBasePath + "/2fa"
	// playerTwoFactorIssuer is distinct from the control panel issuer so someone
	// enrolled on both surfaces sees two distinguishable authenticator
	// entries.
	playerTwoFactorIssuer = "GG Scale"

	msgTwoFactorUnavailable = "Two-factor authentication is not available on this server."
	msgTwoFactorBadCode     = "That code is incorrect."
	msgTwoFactorLocked      = "Too many attempts. Try again later."
	// msgTwoFactorBroken covers a secret that no configured key can open —
	// the operator changed or removed key material after enrollments.
	msgTwoFactorBroken = "Two-factor authentication is temporarily unavailable. Contact support."
	// msgSetPasswordFirst refuses two-factor setup for an account with no
	// password: setup must be confirmed with the current password.
	msgSetPasswordFirst = "Set a password first: use the forgot-password page, then come back."
	// msgTwoFactorAlreadyOn answers a second confirm, for example from a double
	// click: the browser does not show the page of the first one.
	msgTwoFactorAlreadyOn = "Two-factor authentication is enabled. If you did not save your backup codes, make new ones below."
)

// These alias the shared twofactor verify sentinels so the challenge and
// account-page error mapping stays unchanged while the security-sensitive
// verify logic itself lives once in the twofactor package.
var (
	errTwoFactorBadCode     = twofactor.ErrBadCode
	errTwoFactorLocked      = twofactor.ErrLocked
	errTwoFactorUnavailable = twofactor.ErrUnavailable
)

var (
	// errSignInEnded: a password change, a disable or the start of two-factor
	// sign-in came after the sign-in proved the owner.
	errSignInEnded = errors.New("players: access ended during the sign-in")
	// errPasswordMoved: the password is not the one the request compared.
	errPasswordMoved = errors.New("players: password changed after the compare")
)

// finishAccountLogin is the single post-password gate: the login POST and
// the email-verify POST both land here, so the TOTP challenge cannot be
// bypassed by finishing a login through the verify path.
func (h *Handler) finishAccountLogin(w http.ResponseWriter, r *http.Request, accountID pgtype.UUID, email string, epoch int32) {
	row, found, err := h.getAccountTOTP(r.Context(), accountID)
	if err != nil {
		webutil.InternalError(w, "account login: two-factor lookup", err)
		return
	}
	if found && row.ConfirmedAt.Valid && !h.trustedAccountDeviceOK(r, accountID) {
		if h.twoFactor == nil {
			// Fail closed: an enrolled account never logs in without its
			// second factor, even when the operator removed the key.
			h.renderAccountLogin(w, r, http.StatusServiceUnavailable, email, "Two-factor authentication is unavailable on this server. Contact support.")
			return
		}
		h.setAccountTwoFactorCookie(w, fromPgUUID(accountID), email, epoch)
		h.metrics.Login(observability.SurfacePlayer, observability.LoginTwoFactorRequired)
		http.Redirect(w, r, accountChallengePath, http.StatusSeeOther)
		return
	}
	var cookie *http.Cookie
	if err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) (err error) {
		cookie, err = h.insertAccountSession(r.Context(), tx, accountID, epoch)
		return err
	}); err != nil {
		webutil.InternalError(w, "account login: session", err)
		return
	}
	h.endAccountLogin(w, r, cookie)
}

func (h *Handler) endAccountLogin(w http.ResponseWriter, r *http.Request, cookie *http.Cookie) {
	http.SetCookie(w, cookie)
	h.metrics.PlayerSessionOpened()
	h.metrics.Login(observability.SurfacePlayer, observability.LoginOK)
	http.Redirect(w, r, accountBasePath+"/", http.StatusSeeOther)
}

func (h *Handler) setAccountTwoFactorCookie(w http.ResponseWriter, accountID uuid.UUID, email string, epoch int32) {
	value := twofactor.EncodePending(h.twoFactor.PendingKey(), twofactor.Pending{
		Subject:   accountID.String(),
		Email:     email,
		ExpiresAt: h.now().Add(twofactor.PendingTTL).Unix(),

		SessionEpoch: epoch,
	})
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     accountTwoFactorCookieName,
		Value:    value,
		Path:     accountBasePath,
		MaxAge:   int(twofactor.PendingTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *Handler) clearAccountTwoFactorCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     accountTwoFactorCookieName,
		Value:    "",
		Path:     accountBasePath,
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

// accountPending is a sign-in that waits for its two-factor code.
// SessionEpoch is the epoch that the first step read with its proof.
type accountPending struct {
	AccountID    uuid.UUID
	Email        string
	SessionEpoch int32
}

func (h *Handler) accountTwoFactorPending(r *http.Request) (accountPending, bool) {
	if h.twoFactor == nil {
		return accountPending{}, false
	}
	c, err := r.Cookie(accountTwoFactorCookieName)
	if err != nil {
		return accountPending{}, false
	}
	p, ok := twofactor.DecodePending(h.twoFactor.PendingKey(), c.Value, h.now())
	if !ok {
		return accountPending{}, false
	}
	id, err := uuid.Parse(p.Subject)
	if err != nil {
		return accountPending{}, false
	}
	return accountPending{AccountID: id, Email: p.Email, SessionEpoch: p.SessionEpoch}, true
}

func (h *Handler) getAccountTOTP(ctx context.Context, accountID pgtype.UUID) (sqlcgen.GetPlayerAccountTOTPRow, bool, error) {
	var row sqlcgen.GetPlayerAccountTOTPRow
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		row, qerr = sqlcgen.New(tx).GetPlayerAccountTOTP(ctx, accountID)
		return qerr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	return row, true, nil
}

func (h *Handler) trustedAccountDeviceOK(r *http.Request, accountID pgtype.UUID) bool {
	c, err := r.Cookie(accountTrustCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	hash := sha256.Sum256([]byte(c.Value))
	found := false
	err = h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		_, qerr := sqlcgen.New(tx).GetPlayerAccountTrustedDevice(r.Context(), sqlcgen.GetPlayerAccountTrustedDeviceParams{
			TokenHash:       hash[:],
			PlayerAccountID: accountID,
		})
		if errors.Is(qerr, pgx.ErrNoRows) {
			return nil
		}
		found = qerr == nil
		return qerr
	})
	return err == nil && found
}

func (h *Handler) mintAccountTrustedDevice(ctx context.Context, w http.ResponseWriter, accountID pgtype.UUID, epoch int32) error {
	token, err := webutil.RandomHex("", 32)
	if err != nil {
		return err
	}
	hash := sha256.Sum256([]byte(token))
	expires := h.now().Add(twofactor.TrustedDeviceTTL)
	if err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		n, err := sqlcgen.New(tx).CreatePlayerAccountTrustedDevice(ctx, sqlcgen.CreatePlayerAccountTrustedDeviceParams{
			PlayerAccountID: accountID,
			SessionEpoch:    epoch,
			TokenHash:       hash[:],
			ExpiresAt:       pgtype.Timestamptz{Time: expires, Valid: true},
		})
		if err == nil && n == 0 {
			return errSignInEnded
		}
		return err
	}); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     accountTrustCookieName,
		Value:    token,
		Path:     accountBasePath,
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
	return nil
}

func (h *Handler) reserveAccountTOTPAttempt(ctx context.Context, accountID pgtype.UUID) error {
	lockoutUntil := pgtype.Timestamptz{Time: h.now().Add(twofactor.LockoutDuration), Valid: true}
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		_, qerr := sqlcgen.New(tx).ReservePlayerAccountTOTPAttempt(ctx, sqlcgen.ReservePlayerAccountTOTPAttemptParams{
			PlayerAccountID: accountID,
			MaxAttempts:     int32(twofactor.MaxAttempts),
			LockoutUntil:    lockoutUntil,
		})
		return qerr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errTwoFactorLocked
	}
	return err
}

// verifyAccountTwoFactorCode validates a TOTP or backup code against the
// confirmed credential under the shared attempt cap. The security-sensitive
// flow (lockout, replay, attempt accounting) lives in twofactor.Verify; this
// binds it to the player account's persistence.
func (h *Handler) verifyAccountTwoFactorCode(ctx context.Context, accountID pgtype.UUID, code string, allowBackup bool) error {
	_, err := twofactor.Verify(ctx, h.twoFactor, accountTOTPStore{h: h, accountID: accountID}, code, h.now(), allowBackup)
	return err
}

// verifyAccountSignInCode is verifyAccountTwoFactorCode for a sign-in: the
// session is made in the transaction that uses up the code.
func (h *Handler) verifyAccountSignInCode(ctx context.Context, accountID pgtype.UUID, epoch int32, code string) (cookie *http.Cookie, err error) {
	store := accountTOTPStore{h: h, accountID: accountID, onAccept: func(tx pgx.Tx, _ string) (err error) {
		cookie, err = h.insertAccountSession(ctx, tx, accountID, epoch)
		return err
	}}
	_, err = twofactor.Verify(ctx, h.twoFactor, store, code, h.now(), true)
	return cookie, err
}

// accountTOTPStore adapts one player account's TOTP persistence to
// twofactor.Store.
type accountTOTPStore struct {
	h         *Handler
	accountID pgtype.UUID
	// onAccept can be nil. It runs in the transaction that uses up the code.
	onAccept func(tx pgx.Tx, method string) error
}

func (s accountTOTPStore) Credential(ctx context.Context) (twofactor.Credential, bool, error) {
	row, found, err := s.h.getAccountTOTP(ctx, s.accountID)
	if err != nil || !found {
		return twofactor.Credential{}, found, err
	}
	return twofactor.Credential{
		SecretEnc:   row.SecretEnc,
		SecretAD:    twofactor.PlayerAccountSecretAD(uuid.UUID(s.accountID.Bytes)),
		Confirmed:   row.ConfirmedAt.Valid,
		Locked:      row.LockedUntil.Valid,
		LockedUntil: row.LockedUntil.Time,
	}, true, nil
}

func (s accountTOTPStore) ReserveAttempt(ctx context.Context) error {
	return s.h.reserveAccountTOTPAttempt(ctx, s.accountID)
}

func (s accountTOTPStore) ReleaseAttempt(ctx context.Context) error {
	return s.h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).ReleasePlayerAccountTOTPAttempt(ctx, sqlcgen.ReleasePlayerAccountTOTPAttemptParams{
			PlayerAccountID: s.accountID,
			MaxAttempts:     int32(twofactor.MaxAttempts),
		})
	})
}

func (s accountTOTPStore) ClearEndedLock(ctx context.Context, now time.Time) error {
	return s.h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).ClearEndedPlayerAccountTOTPLock(ctx, sqlcgen.ClearEndedPlayerAccountTOTPLockParams{
			PlayerAccountID: s.accountID,
			Now:             pgtype.Timestamptz{Time: now, Valid: true},
		})
	})
}

// accept runs use, and when it reports true, clears the attempts and runs
// onAccept, all in one transaction.
func (s accountTOTPStore) accept(ctx context.Context, method string, use func(q *sqlcgen.Queries) (bool, error)) (bool, error) {
	accepted := false
	err := s.h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		ok, err := use(q)
		if err != nil || !ok {
			return err
		}
		if err := q.ResetPlayerAccountTOTPAttempts(ctx, s.accountID); err != nil {
			return err
		}
		accepted = true
		if s.onAccept == nil {
			return nil
		}
		return s.onAccept(tx, method)
	})
	return accepted && err == nil, err
}

func (s accountTOTPStore) AcceptStep(ctx context.Context, step int64) (bool, error) {
	return s.accept(ctx, twofactor.MethodTOTP, func(q *sqlcgen.Queries) (bool, error) {
		rows, err := q.SetPlayerAccountTOTPLastUsedStep(ctx, sqlcgen.SetPlayerAccountTOTPLastUsedStepParams{
			PlayerAccountID: s.accountID,
			LastUsedStep:    step,
		})
		return rows > 0, err
	})
}

func (s accountTOTPStore) AcceptBackupCode(ctx context.Context, hash []byte) (bool, error) {
	return s.accept(ctx, twofactor.MethodBackupCode, func(q *sqlcgen.Queries) (bool, error) {
		_, err := q.ConsumePlayerAccountTOTPBackupCode(ctx, sqlcgen.ConsumePlayerAccountTOTPBackupCodeParams{
			PlayerAccountID: s.accountID,
			CodeHash:        hash,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	})
}

// --- challenge --------------------------------------------------------------

func (h *Handler) accountTwoFactorChallengePage(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.accountTwoFactorPending(r); !ok {
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	}
	webutil.Render(r, w, AccountTwoFactorChallengePage(AccountTwoFactorChallengeView{CSRFToken: h.csrf(r)}))
}

func (h *Handler) accountTwoFactorChallenge(w http.ResponseWriter, r *http.Request) {
	pending, ok := h.accountTwoFactorPending(r)
	if !ok {
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	// The account must be active and its password still the one of the first
	// step. This comes before the code: a person who knew the old password
	// must not use up the attempts of the owner. The session insert checks the
	// epoch again.
	var row sqlcgen.GetPlayerAccountByEmailRow
	err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		var qerr error
		row, qerr = sqlcgen.New(tx).GetPlayerAccountByEmail(r.Context(), pending.Email)
		return qerr
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		webutil.InternalError(w, "account 2fa challenge: account", err)
		return
	}
	if err != nil || fromPgUUID(row.ID) != pending.AccountID || row.DisabledAt.Valid || row.SessionEpoch != pending.SessionEpoch {
		h.clearAccountTwoFactorCookie(w)
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	}
	cookie, err := h.verifyAccountSignInCode(r.Context(), row.ID, pending.SessionEpoch, r.Form.Get("code"))
	switch {
	case errors.Is(err, errTwoFactorLocked):
		h.metrics.Login(observability.SurfacePlayer, observability.LoginLocked)
		webutil.RenderStatus(r, w, http.StatusTooManyRequests, AccountTwoFactorChallengePage(AccountTwoFactorChallengeView{Error: msgTwoFactorLocked, CSRFToken: h.csrf(r)}))
		return
	case errors.Is(err, errTwoFactorBadCode):
		h.metrics.Login(observability.SurfacePlayer, observability.LoginInvalid)
		webutil.RenderStatus(r, w, http.StatusUnauthorized, AccountTwoFactorChallengePage(AccountTwoFactorChallengeView{Error: msgTwoFactorBadCode, CSRFToken: h.csrf(r)}))
		return
	case errors.Is(err, errTwoFactorUnavailable):
		webutil.RenderStatus(r, w, http.StatusServiceUnavailable, AccountTwoFactorChallengePage(AccountTwoFactorChallengeView{Error: msgTwoFactorBroken, CSRFToken: h.csrf(r)}))
		return
	case err != nil:
		webutil.InternalError(w, "account 2fa challenge", err)
		return
	}

	h.clearAccountTwoFactorCookie(w)
	if r.Form.Get("trust_device") != "" {
		if err := h.mintAccountTrustedDevice(r.Context(), w, row.ID, pending.SessionEpoch); err != nil {
			slog.ErrorContext(r.Context(), "account trusted device create", "err", err)
		}
	}
	h.endAccountLogin(w, r, cookie)
}

// --- management -------------------------------------------------------------

func (h *Handler) accountTwoFactorView(r *http.Request, sess accountSession) (AccountTwoFactorView, error) {
	vm := AccountTwoFactorView{
		AccountEmail: sess.Email,
		CSRFToken:    h.csrf(r),
		Available:    h.twoFactor != nil,
		HasPassword:  sess.HasPassword,
	}
	accountID := toPgUUID(sess.AccountID)
	row, found, err := h.getAccountTOTP(r.Context(), accountID)
	if err != nil {
		return vm, err
	}
	if !found || !row.ConfirmedAt.Valid {
		return vm, nil
	}
	vm.Enabled = true
	var remaining int64
	err = h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		var qerr error
		remaining, qerr = sqlcgen.New(tx).CountPlayerAccountTOTPBackupCodesRemaining(r.Context(), accountID)
		return qerr
	})
	if err != nil {
		return vm, err
	}
	vm.BackupCodesRemaining = int(remaining)
	return vm, nil
}

func (h *Handler) renderAccountTwoFactor(w http.ResponseWriter, r *http.Request, sess accountSession, status int, mutate func(*AccountTwoFactorView)) {
	vm, err := h.accountTwoFactorView(r, sess)
	if err != nil {
		webutil.InternalError(w, "account 2fa page", err)
		return
	}
	if mutate != nil {
		mutate(&vm)
	}
	webutil.RenderStatus(r, w, status, AccountTwoFactorPage(vm))
}

func (h *Handler) accountTwoFactorPage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	h.renderAccountTwoFactor(w, r, sess, http.StatusOK, nil)
}

func (h *Handler) accountTwoFactorSetup(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	if h.twoFactor == nil {
		h.renderAccountTwoFactor(w, r, sess, http.StatusConflict, func(vm *AccountTwoFactorView) { vm.Error = msgTwoFactorUnavailable })
		return
	}
	if _, ok := h.accountSetupPasswordConfirmed(w, r, sess); !ok {
		return
	}
	key, err := twofactor.GenerateKey(playerTwoFactorIssuer, sess.Email)
	if err != nil {
		webutil.InternalError(w, "account 2fa setup", err)
		return
	}
	secretEnc, err := h.twoFactor.EncryptFor([]byte(key.Secret()), twofactor.PlayerAccountSecretAD(sess.AccountID))
	if err != nil {
		webutil.InternalError(w, "account 2fa setup", err)
		return
	}
	err = h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		_, qerr := sqlcgen.New(tx).UpsertPlayerAccountTOTPPending(r.Context(), sqlcgen.UpsertPlayerAccountTOTPPendingParams{
			PlayerAccountID: toPgUUID(sess.AccountID),
			SecretEnc:       secretEnc,
		})
		return qerr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		h.renderAccountTwoFactor(w, r, sess, http.StatusConflict, func(vm *AccountTwoFactorView) { vm.Error = "Two-factor authentication is already enabled." })
		return
	}
	if err != nil {
		webutil.InternalError(w, "account 2fa setup", err)
		return
	}
	h.renderAccountTwoFactorSetup(w, r, sess.Email, key, http.StatusOK, "")
}

func (h *Handler) renderAccountTwoFactorSetup(w http.ResponseWriter, r *http.Request, accountEmail string, key *otp.Key, status int, errMsg string) {
	qr, err := twofactor.QRPNGDataURI(key)
	if err != nil {
		webutil.InternalError(w, "account 2fa setup", err)
		return
	}
	webutil.NoStore(w)
	webutil.RenderStatus(r, w, status, AccountTwoFactorSetupPage(AccountTwoFactorSetupView{
		AccountEmail: accountEmail,
		CSRFToken:    h.csrf(r),
		QRDataURI:    qr,
		Secret:       twofactor.GroupSecret(key.Secret()),
		Error:        errMsg,
	}))
}

func (h *Handler) accountTwoFactorConfirm(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	if h.twoFactor == nil {
		h.renderAccountTwoFactor(w, r, sess, http.StatusConflict, func(vm *AccountTwoFactorView) { vm.Error = msgTwoFactorUnavailable })
		return
	}
	// The password comes before the code: a wrong password must not show
	// the pending secret again.
	compared, ok := h.accountSetupPasswordConfirmed(w, r, sess)
	if !ok {
		return
	}
	accountID := toPgUUID(sess.AccountID)
	row, found, err := h.getAccountTOTP(r.Context(), accountID)
	if err != nil {
		webutil.InternalError(w, "account 2fa confirm", err)
		return
	}
	alreadyOn := func() {
		h.renderAccountTwoFactor(w, r, sess, http.StatusOK, func(vm *AccountTwoFactorView) { vm.Message = msgTwoFactorAlreadyOn })
	}
	if !found {
		http.Redirect(w, r, accountTwoFactorPath, http.StatusSeeOther)
		return
	}
	if row.ConfirmedAt.Valid {
		alreadyOn()
		return
	}
	secret, err := h.twoFactor.DecryptFor(row.SecretEnc, twofactor.PlayerAccountSecretAD(sess.AccountID))
	if err != nil {
		webutil.InternalError(w, "account 2fa confirm", err)
		return
	}
	step, ok := twofactor.ValidateCode(string(secret), r.Form.Get("code"), h.now())
	if !ok {
		key, kerr := twofactor.KeyFromParts(playerTwoFactorIssuer, sess.Email, string(secret))
		if kerr != nil {
			webutil.InternalError(w, "account 2fa confirm", kerr)
			return
		}
		h.renderAccountTwoFactorSetup(w, r, sess.Email, key, http.StatusUnprocessableEntity, msgTwoFactorBadCode)
		return
	}
	codes, err := twofactor.GenerateBackupCodes()
	if err != nil {
		webutil.InternalError(w, "account 2fa confirm", err)
		return
	}
	confirmed := false
	err = h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		rows, qerr := q.ConfirmPlayerAccountTOTP(r.Context(), sqlcgen.ConfirmPlayerAccountTOTPParams{
			PlayerAccountID: accountID,
			LastUsedStep:    step,
			SecretEnc:       row.SecretEnc,
		})
		if qerr != nil {
			return qerr
		}
		if rows == 0 {
			return nil
		}
		confirmed = true
		// Before the devices and sessions end: a sign-in that waits for this
		// row then gets no device, and its session does not work.
		epoch, qerr := q.BumpPlayerAccountSessionEpoch(r.Context(), sqlcgen.BumpPlayerAccountSessionEpochParams{
			ID: accountID, ComparedHash: compared,
		})
		if errors.Is(qerr, pgx.ErrNoRows) {
			return errPasswordMoved
		}
		if qerr != nil {
			return qerr
		}
		if qerr := h.keepAccountSession(r.Context(), q, r, accountID, epoch); qerr != nil {
			return qerr
		}
		if qerr := h.replaceAccountBackupCodes(r.Context(), q, accountID, codes); qerr != nil {
			return qerr
		}
		if qerr := q.DeletePlayerAccountTrustedDevicesForAccount(r.Context(), accountID); qerr != nil {
			return qerr
		}
		return h.revokeOtherAccountSessions(r.Context(), q, r, accountID)
	})
	if errors.Is(err, errPasswordMoved) {
		h.renderWrongAccountPassword(w, r, sess, "setup_password")
		return
	}
	if err != nil {
		webutil.InternalError(w, "account 2fa confirm", err)
		return
	}
	if !confirmed {
		alreadyOn()
		return
	}
	webutil.NoStore(w)
	webutil.Render(r, w, AccountTwoFactorBackupCodesPage(AccountTwoFactorBackupCodesView{
		AccountEmail: sess.Email,
		CSRFToken:    h.csrf(r),
		Message:      "Two-factor authentication is enabled. Save these backup codes somewhere safe — they are shown only once and are the only way back in if you lose your authenticator.",
		Codes:        codes,
	}))
}

func (h *Handler) replaceAccountBackupCodes(ctx context.Context, q *sqlcgen.Queries, accountID pgtype.UUID, codes []string) error {
	if err := q.DeletePlayerAccountTOTPBackupCodes(ctx, accountID); err != nil {
		return err
	}
	rows := make([]sqlcgen.InsertPlayerAccountTOTPBackupCodesParams, len(codes))
	for i, code := range codes {
		rows[i] = sqlcgen.InsertPlayerAccountTOTPBackupCodesParams{
			PlayerAccountID: accountID,
			CodeHash:        twofactor.HashBackupCode(code),
		}
	}
	_, err := q.InsertPlayerAccountTOTPBackupCodes(ctx, rows)
	return err
}

// revokeOtherAccountSessions revokes every session except the one attached
// to this request, keyed by the current cookie's refresh hash.
func (h *Handler) revokeOtherAccountSessions(ctx context.Context, q *sqlcgen.Queries, r *http.Request, accountID pgtype.UUID) error {
	c, err := r.Cookie(accountSessionCookieName)
	if err != nil {
		return nil
	}
	hash := sha256.Sum256([]byte(c.Value))
	return q.RevokeOtherPlayerAccountSessions(ctx, sqlcgen.RevokeOtherPlayerAccountSessionsParams{
		PlayerAccountID: accountID,
		KeepRefreshHash: hash[:],
	})
}

// keepAccountSession moves the session of this request to a new epoch of the
// account, so the request that made the epoch stays signed in.
func (h *Handler) keepAccountSession(ctx context.Context, q *sqlcgen.Queries, r *http.Request, accountID pgtype.UUID, epoch int32) error {
	c, err := r.Cookie(accountSessionCookieName)
	if err != nil {
		return nil
	}
	hash := sha256.Sum256([]byte(c.Value))
	return q.SetPlayerAccountSessionEpoch(ctx, sqlcgen.SetPlayerAccountSessionEpochParams{
		SessionEpoch:    epoch,
		RefreshHash:     hash[:],
		PlayerAccountID: accountID,
	})
}

// comparedAccountPassword checks the current password of the account. It also
// returns the hash that it compared, for a write that must not land over a
// newer password.
func (h *Handler) comparedAccountPassword(ctx context.Context, email, password string) ([]byte, bool, error) {
	var row sqlcgen.GetPlayerAccountByEmailRow
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		row, qerr = sqlcgen.New(tx).GetPlayerAccountByEmail(ctx, email)
		return qerr
	})
	if err != nil {
		// The acting user is logged in, so a missing row is an internal fault,
		// not a wrong password — surface it as such rather than a 401.
		return nil, false, err
	}
	return row.PasswordHash, webutil.PasswordMatches(row.PasswordHash, dummyPlayerBcryptHash, password), nil
}

// accountPasswordConfirmed checks the current password for the two-factor
// management actions, and returns the hash that it compared. An account with
// no password skips it: the authenticator code that these actions also need
// is then the only check. It returns false when it has written the response.
func (h *Handler) accountPasswordConfirmed(w http.ResponseWriter, r *http.Request, sess accountSession, field string) ([]byte, bool) {
	if !sess.HasPassword {
		return nil, true
	}
	compared, passwordOK, err := h.comparedAccountPassword(r.Context(), sess.Email, r.Form.Get("current_password"))
	if err != nil {
		webutil.InternalError(w, "account 2fa password check", err)
		return nil, false
	}
	if !passwordOK {
		h.renderWrongAccountPassword(w, r, sess, field)
		return nil, false
	}
	return compared, true
}

func (h *Handler) renderWrongAccountPassword(w http.ResponseWriter, r *http.Request, sess accountSession, field string) {
	h.renderAccountTwoFactor(w, r, sess, http.StatusUnauthorized, func(vm *AccountTwoFactorView) {
		vm.FieldErrors = map[string]string{field: "Current password is incorrect"}
	})
}

// accountSetupPasswordConfirmed checks the current password before each
// step of two-factor setup, so a stolen session alone cannot turn it on. An
// account with no password is refused. It returns false when it has written
// the response.
func (h *Handler) accountSetupPasswordConfirmed(w http.ResponseWriter, r *http.Request, sess accountSession) ([]byte, bool) {
	if !sess.HasPassword {
		h.renderAccountTwoFactor(w, r, sess, http.StatusConflict, func(vm *AccountTwoFactorView) { vm.Error = msgSetPasswordFirst })
		return nil, false
	}
	return h.accountPasswordConfirmed(w, r, sess, "setup_password")
}

func (h *Handler) accountTwoFactorDisable(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	if _, ok := h.accountPasswordConfirmed(w, r, sess, "disable_password"); !ok {
		return
	}
	accountID := toPgUUID(sess.AccountID)
	err := h.verifyAccountTwoFactorCode(r.Context(), accountID, r.Form.Get("code"), true)
	if handled := h.renderAccountTwoFactorCodeError(w, r, sess, err, "disable_code"); handled {
		return
	}
	err = h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if qerr := q.DeletePlayerAccountTOTP(r.Context(), accountID); qerr != nil {
			return qerr
		}
		if qerr := q.DeletePlayerAccountTrustedDevicesForAccount(r.Context(), accountID); qerr != nil {
			return qerr
		}
		return h.revokeOtherAccountSessions(r.Context(), q, r, accountID)
	})
	if err != nil {
		webutil.InternalError(w, "account 2fa disable", err)
		return
	}
	h.renderAccountTwoFactor(w, r, sess, http.StatusOK, func(vm *AccountTwoFactorView) {
		vm.Message = "Two-factor authentication disabled."
	})
}

func (h *Handler) accountTwoFactorBackupCodes(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	if _, ok := h.accountPasswordConfirmed(w, r, sess, "regenerate_password"); !ok {
		return
	}
	accountID := toPgUUID(sess.AccountID)
	// Authenticator code only: someone left with nothing but backup codes
	// should disable and re-enroll, not spend their last code minting more.
	err := h.verifyAccountTwoFactorCode(r.Context(), accountID, r.Form.Get("code"), false)
	if handled := h.renderAccountTwoFactorCodeError(w, r, sess, err, "regenerate_code"); handled {
		return
	}
	codes, err := twofactor.GenerateBackupCodes()
	if err != nil {
		webutil.InternalError(w, "account 2fa backup codes", err)
		return
	}
	if err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		return h.replaceAccountBackupCodes(r.Context(), sqlcgen.New(tx), accountID, codes)
	}); err != nil {
		webutil.InternalError(w, "account 2fa backup codes", err)
		return
	}
	webutil.NoStore(w)
	webutil.Render(r, w, AccountTwoFactorBackupCodesPage(AccountTwoFactorBackupCodesView{
		AccountEmail: sess.Email,
		CSRFToken:    h.csrf(r),
		Message:      "New backup codes generated. Your old codes no longer work.",
		Codes:        codes,
	}))
}

// renderAccountTwoFactorCodeError maps verifyAccountTwoFactorCode failures
// onto the management page. Returns true when it wrote a response.
func (h *Handler) renderAccountTwoFactorCodeError(w http.ResponseWriter, r *http.Request, sess accountSession, err error, field string) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, errTwoFactorLocked):
		h.renderAccountTwoFactor(w, r, sess, http.StatusTooManyRequests, func(vm *AccountTwoFactorView) {
			vm.FieldErrors = map[string]string{field: msgTwoFactorLocked}
		})
	case errors.Is(err, errTwoFactorBadCode):
		h.renderAccountTwoFactor(w, r, sess, http.StatusUnauthorized, func(vm *AccountTwoFactorView) {
			vm.FieldErrors = map[string]string{field: msgTwoFactorBadCode}
		})
	case errors.Is(err, errTwoFactorUnavailable):
		h.renderAccountTwoFactor(w, r, sess, http.StatusServiceUnavailable, func(vm *AccountTwoFactorView) {
			vm.Error = msgTwoFactorBroken
		})
	default:
		webutil.InternalError(w, "account 2fa code check", err)
	}
	return true
}
