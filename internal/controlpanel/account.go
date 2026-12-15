package controlpanel

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/auditlog"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/webutil"
)

func (h *Handler) accountPage(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	errMsg, okMsg := ssoNoticeFromRequest(r)
	h.renderAccount(w, r, session, http.StatusOK, func(vm *AccountView) {
		vm.Error, vm.Message = errMsg, okMsg
	})
}

func (h *Handler) updatePassword(w http.ResponseWriter, r *http.Request) {
	if !webutil.ParseForm(w, r) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	current := r.Form.Get("current_password")
	next := r.Form.Get("new_password")
	if len(next) < minControlPanelPassLen {
		h.renderAccount(w, r, session, http.StatusUnprocessableEntity, func(vm *AccountView) {
			vm.FieldErrors = map[string]string{"new_password": "Password must be at least 12 characters"}
		})
		return
	}

	wrongPassword := func() {
		h.renderAccount(w, r, session, http.StatusUnauthorized, func(vm *AccountView) {
			vm.FieldErrors = map[string]string{"current_password": "Current password is incorrect"}
		})
	}
	compared, passwordOK, err := h.comparedAccountPassword(r.Context(), session.User.Email, current)
	if err != nil {
		http.Error(w, "account lookup failed", http.StatusInternalServerError)
		return
	}
	if !passwordOK {
		wrongPassword()
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(next), bcryptCost)
	if err != nil {
		http.Error(w, "password hash failed", http.StatusInternalServerError)
		return
	}
	errPasswordMoved := errors.New("password changed after the compare")
	if err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		n, err := q.ChangeControlPanelPassword(r.Context(), sqlcgen.ChangeControlPanelPasswordParams{
			ID:           session.User.ID,
			PasswordHash: hash,
			ComparedHash: compared,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return errPasswordMoved
		}
		if err := q.RevokeAllControlPanelSessionsForUser(r.Context(), session.User.ID); err != nil {
			return err
		}
		// Any outstanding forgot-password links die with the old password.
		if err := q.InvalidateControlPanelPasswordResets(r.Context(), session.User.ID); err != nil {
			return err
		}
		// A password change is exactly when remembered devices should stop
		// skipping the 2FA challenge.
		if err := h.deleteTrustedDevices(r.Context(), tx, session.User.ID); err != nil {
			return err
		}
		return auditlog.WritePlatform(r.Context(), tx, session.User.ID, "control_panel.password_change", "", nil)
	}); errors.Is(err, errPasswordMoved) {
		wrongPassword()
		return
	} else if err != nil {
		http.Error(w, "password update failed", http.StatusInternalServerError)
		return
	}
	h.clearSessionCookie(w)
	htmxRedirect(w, r, pathControlPanelLogin)
}
