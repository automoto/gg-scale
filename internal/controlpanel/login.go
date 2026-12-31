package controlpanel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/auditlog"
	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	bcryptCost             = 12
	loginFailureLimit      = 10
	loginLockoutPeriod     = 15 * time.Minute
	minControlPanelPassLen = 12
	// maxControlPanelPassBytes is bcrypt's input limit; longer passwords make
	// GenerateFromPassword fail, so reject them as a validation error.
	maxControlPanelPassBytes = 72
	msgControlPanelPassword  = "Password must be between 12 and 72 characters. Accented letters and emoji count as more than one"
)

// validControlPanelPassword checks the length of a new password.
func validControlPanelPassword(password string) bool {
	return len(password) >= minControlPanelPassLen && len(password) <= maxControlPanelPassBytes
}

var dummyControlPanelBcryptHash = mustGenerateControlPanelDummyHash()

type setupInput struct {
	Token    string
	Email    string
	Password string
}

// setupOffered reports whether this host still offers first-run setup. While
// it does, it reads whether a control panel user exists: another host can
// have made the first admin. Then it stops the offer here too. A host with no
// offer makes no query. With no database (unit tests) the read is skipped.
func (h *Handler) setupOffered(ctx context.Context) (bool, error) {
	if h.bootstrap == nil || !h.bootstrap.Pending() {
		return false, nil
	}
	if h.pool == nil {
		return true, nil
	}
	var count int64
	if err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var err error
		count, err = sqlcgen.New(tx).CountControlPanelUsers(ctx)
		return err
	}); err != nil {
		return false, err
	}
	if count > 0 {
		h.bootstrap.complete()
		return false, nil
	}
	return true, nil
}

// requireSetupOffer writes the answer of a host with no setup offer, or a
// server error, and returns false in both cases.
func (h *Handler) requireSetupOffer(w http.ResponseWriter, r *http.Request) bool {
	offered, err := h.setupOffered(r.Context())
	if err != nil {
		webutil.InternalError(w, "control panel setup: count users", err)
		return false
	}
	if !offered {
		http.Error(w, msgSetupUnavailable, http.StatusGone)
		return false
	}
	return true
}

func (h *Handler) setupTokenPage(w http.ResponseWriter, r *http.Request) {
	if !h.requireSetupOffer(w, r) {
		return
	}
	webutil.Render(r, w, SetupTokenPage(SetupTokenView{TokenFilePath: h.bootstrap.TokenFilePath()}))
}

func (h *Handler) verifySetupToken(w http.ResponseWriter, r *http.Request) {
	if !h.requireSetupOffer(w, r) {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	token := r.Form.Get("bootstrap_token")
	if !h.bootstrap.tokenMatches(token) {
		webutil.RenderStatus(r, w, http.StatusUnauthorized, SetupTokenPage(SetupTokenView{
			TokenFilePath: h.bootstrap.TokenFilePath(),
			FieldErrors:   map[string]string{"bootstrap_token": "Invalid bootstrap token"},
		}))

		return
	}
	webutil.Render(r, w, SetupAdminPage(SetupAdminView{Token: token}))
}

func (h *Handler) completeSetup(w http.ResponseWriter, r *http.Request) {
	if !h.requireSetupOffer(w, r) {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	in := setupInput{
		Token:    r.Form.Get("bootstrap_token"),
		Email:    normalizeEmail(r.Form.Get("email")),
		Password: r.Form.Get("password"),
	}
	user, err := h.createFirstAdmin(r, in)
	if err == nil {
		// The first admin is created unverified. Instead of
		// bouncing them to the login form (a second, confusing sign-in),
		// start verification immediately, park the verify-pending cookie,
		// and land them straight on the verify screen.
		if startErr := h.startVerification(r.Context(), user.ID, user.Email); startErr != nil && !errors.Is(startErr, errVerifyResendTooSoon) {
			if errors.Is(startErr, errVerificationDelivery) {
				slog.ErrorContext(r.Context(), "control panel setup verification delivery", "err", startErr)
				verificationDeliveryUnavailable(w)
				return
			}
			http.Error(w, "verification start failed", http.StatusInternalServerError)
			return
		}
		h.setVerifyPendingCookie(w, verifyPendingPayload{UserID: user.ID, Email: user.Email, SessionEpoch: user.SessionEpoch})
		htmxRedirect(w, r, "/v1/control-panel/verify")
		return
	}
	switch {
	case errors.Is(err, errInvalidCredentials):
		webutil.RenderStatus(r, w, http.StatusUnauthorized, SetupTokenPage(SetupTokenView{
			TokenFilePath: h.bootstrap.TokenFilePath(),
			Error:         "Bootstrap token no longer valid. Please re-enter it.",
		}))

	case errors.Is(err, errBootstrapUnavailable):
		http.Error(w, msgSetupUnavailable, http.StatusGone)
	case errors.Is(err, errInvalidSignup):
		view := SetupAdminView{Token: in.Token, Email: in.Email, FieldErrors: map[string]string{}}
		if !validControlPanelEmail(in.Email) {
			view.FieldErrors["email"] = "Enter a valid email address"
		}
		if !validControlPanelPassword(in.Password) {
			view.FieldErrors["password"] = msgControlPanelPassword
		}
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, SetupAdminPage(view))
	default:
		webutil.InternalError(w, "control panel setup: create first admin", err)
	}
}

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	errMsg, _ := ssoNoticeFromRequest(r)
	h.renderLogin(w, r, http.StatusOK, "", errMsg)
}

func (h *Handler) renderLogin(w http.ResponseWriter, r *http.Request, status int, email, errMsg string) {
	webutil.RenderStatus(r, w, status, LoginPage(LoginView{Email: email, Error: errMsg, Providers: h.ssoButtons(), TurnstileSiteKey: h.turnstile.Key()}))
}

// requireVerification mints a fresh code and sends a user with an
// unverified email to the verify page in place of a session.
func (h *Handler) requireVerification(w http.ResponseWriter, r *http.Request, user controlPanelUser) {
	h.metrics.Login(observability.SurfaceControlPanel, observability.LoginUnverified)
	if startErr := h.startVerification(r.Context(), user.ID, user.Email); startErr != nil && !errors.Is(startErr, errVerifyResendTooSoon) {
		if errors.Is(startErr, errVerificationDelivery) {
			slog.ErrorContext(r.Context(), "control panel login verification delivery", "err", startErr)
			verificationDeliveryUnavailable(w)
			return
		}
		http.Error(w, "verification start failed", http.StatusInternalServerError)
		return
	}
	h.setVerifyPendingCookie(w, verifyPendingPayload{UserID: user.ID, Email: user.Email, SessionEpoch: user.SessionEpoch})
	htmxRedirect(w, r, "/v1/control-panel/verify")
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	if !webutil.ParseForm(w, r) {
		return
	}
	email := normalizeEmail(r.Form.Get("email"))
	if status, msg := h.turnstile.Check(r, h.proxyTrust.ClientIP(r), turnstile.ActionCPLogin); status != 0 {
		h.renderLogin(w, r, status, email, msg)
		return
	}
	password := r.Form.Get("password")
	user, err := h.authenticate(r, email, password)
	if errors.Is(err, errVerifyRequired) {
		// Password is correct but email isn't verified: mint a fresh code
		// and bounce them to the verify page instead of failing.
		h.requireVerification(w, r, user)
		return
	}
	if err != nil {
		status := http.StatusUnauthorized
		msg := "Invalid email or password"
		result := observability.LoginInvalid
		switch {
		case errors.Is(err, errInvalidCredentials):
		case errors.Is(err, errLockedAccount):
			status = http.StatusLocked
			msg = "Account is temporarily locked"
			result = observability.LoginLocked
		default:
			slog.ErrorContext(r.Context(), "control panel login", "err", err)
			status = http.StatusInternalServerError
			msg = "We could not sign you in because of a server error. Your password was not refused. Try again."
			result = observability.LoginError
		}
		h.metrics.Login(observability.SurfaceControlPanel, result)
		h.renderLogin(w, r, status, email, msg)
		return
	}
	h.finishLogin(w, r, user)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	session, ok := sessionFromContext(r.Context())
	if ok {
		// The session ends also when the browser disconnects.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), webutil.SignOutTimeout)
		defer cancel()
		if err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
			if err := sqlcgen.New(tx).RevokeControlPanelSession(ctx, session.ID); err != nil {
				return err
			}
			return auditlog.WritePlatform(ctx, tx, session.User.ID, "control_panel.logout", session.User.Email, nil)
		}); err != nil && !errors.Is(err, db.ErrAccessEnded) {
			webutil.SignOutFailed(w, "control panel sign-out", err)
			return
		}
	}
	h.clearSessionCookie(w)
	htmxRedirect(w, r, pathControlPanelLogin)
}

func (h *Handler) createFirstAdmin(r *http.Request, in setupInput) (controlPanelUser, error) {
	if h.bootstrap == nil || !h.bootstrap.Pending() {
		return controlPanelUser{}, errBootstrapUnavailable
	}
	if !h.bootstrap.tokenMatches(in.Token) {
		return controlPanelUser{}, errInvalidCredentials
	}
	if !validControlPanelEmail(in.Email) || !validControlPanelPassword(in.Password) {
		return controlPanelUser{}, errInvalidSignup
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcryptCost)
	if err != nil {
		return controlPanelUser{}, fmt.Errorf("setup bcrypt: %w", err)
	}

	var created sqlcgen.CreateFirstControlPanelAdminRow
	err = h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		// Two setups at the same time (two hosts, or one token used two
		// times) both see an empty table without this lock.
		if lerr := q.LockFirstControlPanelAdmin(r.Context()); lerr != nil {
			return fmt.Errorf("setup lock: %w", lerr)
		}
		var qerr error
		created, qerr = q.CreateFirstControlPanelAdmin(r.Context(), sqlcgen.CreateFirstControlPanelAdminParams{
			Email:        in.Email,
			PasswordHash: hash,
		})
		if errors.Is(qerr, pgx.ErrNoRows) {
			return errBootstrapUnavailable
		}
		if qerr != nil {
			return qerr
		}
		if h.rbac != nil {
			if gerr := h.rbac.AddPlatformAdminTx(r.Context(), tx, created.ID); gerr != nil {
				return fmt.Errorf("setup platform admin grant: %w", gerr)
			}
		}
		return nil
	})
	if errors.Is(err, errBootstrapUnavailable) {
		// Another host or request made the first admin: stop the offer here too.
		h.bootstrap.complete()
	}
	if err != nil {
		return controlPanelUser{}, err
	}
	h.bootstrap.complete()
	h.reloadRBACPolicy(r.Context())
	h.metrics.Signup(observability.SignupControlPanelUser)
	return controlPanelUser{ID: created.ID, Email: created.Email, IsPlatformAdmin: created.IsPlatformAdmin}, nil
}

func (h *Handler) authenticate(r *http.Request, email, password string) (controlPanelUser, error) {
	if email == "" || password == "" {
		_ = bcrypt.CompareHashAndPassword(dummyControlPanelBcryptHash, []byte(password))
		return controlPanelUser{}, errInvalidCredentials
	}

	var row sqlcgen.GetControlPanelUserByEmailRow
	err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		var err error
		row, err = sqlcgen.New(tx).GetControlPanelUserByEmail(r.Context(), email)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_ = bcrypt.CompareHashAndPassword(dummyControlPanelBcryptHash, []byte(password))
		return controlPanelUser{}, errInvalidCredentials
	}
	if err != nil {
		return controlPanelUser{}, err
	}
	if row.LockedUntil.Valid && h.now().Before(row.LockedUntil.Time) {
		return controlPanelUser{}, errLockedAccount
	}
	// Count the attempt before the compare; a successful login resets it.
	if err := h.reserveLoginAttempt(r, row); err != nil {
		return controlPanelUser{}, err
	}
	if !webutil.PasswordMatches(row.PasswordHash, dummyControlPanelBcryptHash, password) {
		return controlPanelUser{}, errInvalidCredentials
	}
	// The attempt is already counted, so reset it even when the client has
	// gone: a cancelled reset would leave a failure for a correct password.
	resetCtx := context.WithoutCancel(r.Context())
	if err := h.pool.BootstrapQ(resetCtx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).RecordControlPanelLoginSuccess(resetCtx, row.ID)
	}); err != nil {
		return controlPanelUser{}, err
	}
	if !row.EmailVerifiedAt.Valid {
		return controlPanelUser{ID: row.ID, Email: row.Email, IsPlatformAdmin: row.IsPlatformAdmin, SessionEpoch: row.SessionEpoch}, errVerifyRequired
	}
	return controlPanelUser{ID: row.ID, Email: row.Email, IsPlatformAdmin: row.IsPlatformAdmin, SessionEpoch: row.SessionEpoch}, nil
}

var errVerifyRequired = errors.New("control panel: verify required")

// reserveLoginAttempt counts one login attempt, or returns errLockedAccount
// when the account is locked.
func (h *Handler) reserveLoginAttempt(r *http.Request, row sqlcgen.GetControlPanelUserByEmailRow) error {
	// Compute the lockout-until timestamp the SQL CASE branches on. The
	// branch only fires when the increment would tip the row over
	// loginFailureLimit, so the value is only consulted at that boundary.
	now := h.now()
	lockoutUntil := pgtype.Timestamptz{Time: now.Add(loginLockoutPeriod), Valid: true}
	err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		_, err := sqlcgen.New(tx).BumpControlPanelLoginFailure(r.Context(), sqlcgen.BumpControlPanelLoginFailureParams{
			ID:           row.ID,
			FailureLimit: int32(loginFailureLimit),
			LockoutUntil: lockoutUntil,
			Now:          pgtype.Timestamptz{Time: now, Valid: true},
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errLockedAccount
	}
	return err
}

func mustGenerateControlPanelDummyHash() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("dummy-control panel-password-for-timing-equalisation"), bcryptCost)
	if err != nil {
		panic(err)
	}
	return h
}
