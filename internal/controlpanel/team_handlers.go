package controlpanel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	inviteEmailSubjectControlPanel = "You've been invited to GG Scale"
	inviteEmailSubjectPlatform     = "You've been invited as a GG Scale platform admin"
)

func (h *Handler) teamPage(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	members, pending, err := h.listTenantTeam(r.Context(), tenantID)
	if err != nil {
		http.Error(w, "team list failed", http.StatusInternalServerError)
		return
	}
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, TeamPage(TeamView{
		UserEmail:    session.User.Email,
		CSRFToken:    session.CSRFToken,
		TenantID:     tenantID,
		IsOwnerID:    session.User.ID,
		Members:      members,
		Pending:      pending,
		Message:      flashMessage(r),
		FleetEnabled: h.cfg.FleetEnabled,
	}))

}

func (h *Handler) inviteTeamPage(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, InviteTeamPage(InviteTeamView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
		TenantID:  tenantID,
		Role:      roleInviteTenantAdmin,
	}))

}

func (h *Handler) inviteTeammateHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	if !h.requireControlPanelPermission(w, r, tenantID, rbac.ObjectTeam, rbac.ActionManage) {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	email := r.Form.Get("email")
	role := r.Form.Get("role")

	if retry, throttled := h.inviteThrottled(r.Context(), session.User.ID, tenantID, 0, normalizeEmail(email)); throttled {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		h.renderInviteTeamThrottled(w, r, tenantID, email, role, retry)
		return
	}

	res, err := h.createInvite(r.Context(), inviteTeammateInput{
		Email:     email,
		Role:      role,
		TenantID:  &tenantID,
		InvitedBy: session.User.ID,
	})
	if err != nil {
		// The throttle already debited this send; refund so a failed create
		// (duplicate/invalid/transient) doesn't consume the admin's quota.
		h.inviteRefund(r.Context(), session.User.ID, tenantID, 0, normalizeEmail(email))
		h.renderInviteTeamError(w, r, tenantID, email, role, err)
		return
	}

	h.metrics.InviteSent(observability.InviteTeam)
	tenantName := h.tenantDisplayName(r.Context(), tenantID)
	subject := inviteEmailSubjectControlPanel
	if tenantName != "" {
		subject = fmt.Sprintf("You've been invited to \"%s\" on GG Scale", tenantName)
	}
	h.sendInviteEmail(r.Context(), res, subject, tenantName, h.roleExplanation(role))
	redirectFlash(w, r, tenantTeamPath(tenantID), flashInviteSent)
}

func (h *Handler) renderInviteTeamError(w http.ResponseWriter, r *http.Request, tenantID int64, email, role string, err error) {
	session, _ := sessionFromContext(r.Context())
	view := InviteTeamView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
		TenantID:  tenantID,
		Email:     email,
		Role:      role,
	}
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, errInvalidInviteEmail):
		status = http.StatusUnprocessableEntity
		view.FieldErrors = map[string]string{"email": "Enter a valid email address"}
	case errors.Is(err, errInvalidInviteRole):
		status = http.StatusUnprocessableEntity
		view.FieldErrors = map[string]string{"role": "Pick a valid role"}
	case errors.Is(err, errInviteExists):
		status = http.StatusConflict
		view.Error = "An invite for that email is already pending. Revoke it before sending a new one."
	default:
		slog.ErrorContext(r.Context(), "control panel invite create", "err", err)
		view.Error = "Invite could not be sent."
	}
	webutil.RenderStatus(r, w, status, InviteTeamPage(view))
}

func (h *Handler) renderInviteTeamThrottled(w http.ResponseWriter, r *http.Request, tenantID int64, email, role string, retry int) {
	session, _ := sessionFromContext(r.Context())
	webutil.RenderStatus(r, w, http.StatusTooManyRequests, InviteTeamPage(InviteTeamView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
		TenantID:  tenantID,
		Email:     email,
		Role:      role,
		Error:     "Too many invites in a short time. Try again in " + strconv.Itoa(retry) + "s.",
	}))
}

func (h *Handler) revokeInviteHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	if !h.requireControlPanelPermission(w, r, tenantID, rbac.ObjectTeam, rbac.ActionManage) {
		return
	}
	inviteID, ok := parsePathID(w, r, "inviteID")
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	if err := h.requireInviteBelongsToTenant(r.Context(), inviteID, tenantID); err != nil {
		http.Error(w, "invite not found", http.StatusNotFound)
		return
	}
	session, _ := sessionFromContext(r.Context())
	err := h.revokeInvite(r.Context(), session.User.ID, tenantID, inviteID)
	if errors.Is(err, errInviteNotFound) {
		http.Error(w, "invite not found", http.StatusNotFound)
		return
	}
	if err != nil {
		webutil.InternalError(w, "invite revoke", err)
		return
	}
	htmxRedirect(w, r, withFlash(tenantTeamPath(tenantID), flashInviteRevoked))
}

func (h *Handler) updateMemberRoleHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	if !h.requireControlPanelPermission(w, r, tenantID, rbac.ObjectTeam, rbac.ActionManage) {
		return
	}
	targetUserID, ok := parsePathID(w, r, "userID")
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	grant := r.Form.Get("action") == "grant"
	role := r.Form.Get("role")
	session, _ := sessionFromContext(r.Context())
	switch err := h.setTeamMemberRole(r.Context(), session.User.ID, tenantID, targetUserID, role, grant); {
	case err == nil:
		htmxRedirect(w, r, withFlash(tenantTeamPath(tenantID), flashRolesUpdated))
	case errors.Is(err, errInvalidGrantRole):
		http.Error(w, "role not grantable", http.StatusForbidden)
	case errors.Is(err, errMemberNotInTenant):
		http.Error(w, "not a member", http.StatusNotFound)
	default:
		http.Error(w, "role update failed", http.StatusInternalServerError)
	}
}

func (h *Handler) removeMemberHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	if !h.requireControlPanelPermission(w, r, tenantID, rbac.ObjectTeam, rbac.ActionManage) {
		return
	}
	membershipID, ok := parsePathID(w, r, "membershipID")
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	err := h.removeMember(r.Context(), session.User.ID, tenantID, membershipID)
	if errors.Is(err, errCannotRemoveSelf) {
		redirectFlash(w, r, tenantTeamPath(tenantID), flashRemoveSelf)
		return
	}
	if errors.Is(err, errLastOwner) {
		redirectFlash(w, r, tenantTeamPath(tenantID), flashLastOwner)
		return
	}
	if err != nil {
		http.Error(w, "remove failed", http.StatusInternalServerError)
		return
	}
	htmxRedirect(w, r, withFlash(tenantTeamPath(tenantID), flashMemberRemoved))
}

func (h *Handler) revokePlatformInviteHandler(w http.ResponseWriter, r *http.Request) {
	inviteID, ok := parsePathID(w, r, "inviteID")
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	err := h.revokePlatformInvite(r.Context(), session.User.ID, inviteID)
	if errors.Is(err, errInviteNotFound) {
		http.Error(w, "invite not found", http.StatusNotFound)
		return
	}
	if err != nil {
		webutil.InternalError(w, "platform invite revoke", err)
		return
	}
	htmxRedirect(w, r, withFlash(pathPlatformTeam, flashInviteRevoked))
}

func (h *Handler) platformTeamPage(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	if !session.User.IsPlatformAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	admins, pending, err := h.listPlatformTeam(r.Context())
	if err != nil {
		http.Error(w, "list failed", http.StatusInternalServerError)
		return
	}
	webutil.Render(r, w, PlatformTeamPage(PlatformTeamView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
		Admins:    admins,
		Pending:   pending,
		Message:   flashMessage(r),
	}))

}

func (h *Handler) invitePlatformAdminPage(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	if !session.User.IsPlatformAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	webutil.Render(r, w, InvitePlatformAdminPage(InvitePlatformAdminView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
	}))

}

func (h *Handler) invitePlatformAdminHandler(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	if !session.User.IsPlatformAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	email := r.Form.Get("email")
	res, err := h.createInvite(r.Context(), inviteTeammateInput{
		Email:     email,
		Role:      roleInvitePlatformAdmin,
		TenantID:  nil,
		InvitedBy: session.User.ID,
	})
	if err != nil {
		view := InvitePlatformAdminView{
			UserEmail: session.User.Email,
			CSRFToken: session.CSRFToken,
			Email:     email,
		}
		var status int
		switch {
		case errors.Is(err, errInvalidInviteEmail):
			view.FieldErrors = map[string]string{"email": "Enter a valid email address"}
			status = http.StatusUnprocessableEntity
		case errors.Is(err, errInviteExists):
			view.Error = "An invite for that email is already pending."
			status = http.StatusConflict
		default:
			slog.ErrorContext(r.Context(), "platform admin invite create", "err", err)
			view.Error = "Invite could not be sent."
			status = http.StatusInternalServerError
		}
		webutil.RenderStatus(r, w, status, InvitePlatformAdminPage(view))
		return
	}
	h.sendInviteEmail(r.Context(), res, inviteEmailSubjectPlatform, "", "")
	redirectFlash(w, r, pathPlatformTeam, flashInviteSent)
}

func (h *Handler) acceptInvitePage(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	res, err := h.lookupInvite(r.Context(), code)
	if err != nil {
		h.renderInviteLookupError(w, r, err)
		return
	}
	notice, _ := ssoNoticeFromRequest(r)
	webutil.Render(r, w, AcceptInvitePage(AcceptInviteView{
		Code:       code,
		Email:      res.Email,
		Role:       res.Role,
		TenantName: res.TenantName,
		IsPlatform: res.Role == roleInvitePlatformAdmin,
		NewUser:    !res.IsExisting,
		ExpiresAt:  res.ExpiresAt,
		CSRFToken:  webutil.CSRFTokenFromContext(r.Context()),
		Providers:  h.ssoButtons(),
		Notice:     notice,
	}))

}

func (h *Handler) acceptInviteHandler(w http.ResponseWriter, r *http.Request) {
	if !webutil.ParseForm(w, r) {
		return
	}
	code := r.Form.Get("code")
	password := r.Form.Get("password")

	res, err := h.acceptInvite(r.Context(), acceptInviteInput{Code: code, Password: password})
	if err != nil {
		// Reload the lookup view with an error to keep messaging consistent.
		lookup, lerr := h.lookupInvite(r.Context(), code)
		if lerr != nil {
			h.renderInviteLookupError(w, r, lerr)
			return
		}
		view := AcceptInviteView{
			Code:       code,
			Email:      lookup.Email,
			Role:       lookup.Role,
			TenantName: lookup.TenantName,
			IsPlatform: lookup.Role == roleInvitePlatformAdmin,
			NewUser:    !lookup.IsExisting,
			ExpiresAt:  lookup.ExpiresAt,
			CSRFToken:  webutil.CSRFTokenFromContext(r.Context()),
			Providers:  h.ssoButtons(),
		}
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, errWeakPassword):
			status = http.StatusUnprocessableEntity
			view.FieldErrors = map[string]string{"password": "Password must be at least 12 characters."}
		case errors.Is(err, errInvalidCredentials):
			status = http.StatusUnauthorized
			view.FieldErrors = map[string]string{"password": "Incorrect password for that account."}
		case errors.Is(err, errInviteExpired):
			view.Error = "This invite has expired. Ask the inviter to send a new one."
			status = http.StatusGone
		case errors.Is(err, errInviteNotFound):
			view.Error = "Invite not found or already used."
			status = http.StatusNotFound
		case errors.Is(err, errInviteForDisabledAccount):
			view.Error = "This account has been disabled. Contact your platform admin."
			status = http.StatusForbidden
		case errors.Is(err, errLastOwner):
			view.Error = msgInviteLastOwner
			status = http.StatusConflict
		default:
			slog.ErrorContext(r.Context(), "accept invite", "err", err)
			view.Error = "Could not accept invite."
		}
		webutil.RenderStatus(r, w, status, AcceptInvitePage(view))
		return
	}

	if res.IsNewUser {
		h.metrics.Signup(observability.SignupControlPanelUser)
	}
	// Auto-login through the shared 2FA gate so an enrolled account is still
	// challenged for its second factor before a session is minted.
	h.finishLogin(w, r, controlPanelUser{ID: res.UserID, Email: res.Email, SessionEpoch: res.SessionEpoch})
}

// requireInviteBelongsToTenant is a small access check: the invite must be
// scoped to the same tenant the actor is currently administering. Platform
// admins bypass via the platform team page; this path only runs for
// tenant-team invite operations.
func (h *Handler) requireInviteBelongsToTenant(ctx context.Context, inviteID, tenantID int64) error {
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		row, err := sqlcgen.New(tx).GetControlPanelInvitationByID(ctx, inviteID)
		if err != nil {
			return err
		}
		if row.TenantID == nil || *row.TenantID != tenantID {
			return errInviteNotFound
		}
		return nil
	})
}

func (h *Handler) renderInviteLookupError(w http.ResponseWriter, r *http.Request, err error) {
	var status int
	var msg string
	switch {
	case errors.Is(err, errInviteExpired):
		status = http.StatusGone
		msg = "This invite has expired."
	case errors.Is(err, errInviteNotFound):
		status = http.StatusNotFound
		msg = "Invite not found or already used."
	case errors.Is(err, errInviteForDisabledAccount):
		status = http.StatusForbidden
		msg = "This account has been disabled. Contact your platform admin."
	default:
		status = http.StatusInternalServerError
		msg = "Could not load invite."
	}
	webutil.RenderStatus(r, w, status, AcceptInvitePage(AcceptInviteView{Error: msg, CSRFToken: webutil.CSRFTokenFromContext(r.Context())}))
}

// sendInviteEmail mails the invite recipient the magic link. Failure is
// logged but does not block the request — the inviter can re-send. Suppressed
// (unsubscribed) addresses are dropped; the invite itself still exists.
// tenantName, when known, names the tenant the invite joins.
func (h *Handler) sendInviteEmail(ctx context.Context, res inviteResult, subject, tenantName, extra string) {
	if h.mailer == nil || h.cfg.MailFrom == "" {
		slog.WarnContext(ctx, "control panel invite: no mailer configured", "invite_id", res.ID, "email", res.Email)
		return
	}
	if projectadmin.EmailSuppressed(ctx, h.pool, res.Email) {
		return
	}
	link := h.inviteAcceptURL(res.Code)
	intro := "You were invited to GG Scale"
	if tenantName != "" {
		intro = fmt.Sprintf("You were invited to join \"%s\" on GG Scale", tenantName)
	}
	unsubscribe := webutil.EmailUnsubscribeURL(h.cfg.BaseURL, h.verifySigningKey, res.Email)
	body := strings.TrimSpace(fmt.Sprintf(
		"%s (%s role).\n\nClick to accept (expires %s):\n%s\n%s\n\nDon't want invite emails? Unsubscribe: %s",
		intro, res.Role, res.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"), link, extra, unsubscribe,
	))
	if err := h.mailer.Send(ctx, mailer.Message{
		From:            h.cfg.MailFrom,
		To:              []string{res.Email},
		Subject:         subject,
		Body:            body,
		ListUnsubscribe: unsubscribe,
	}); err != nil {
		slog.ErrorContext(ctx, "control panel invite mailer", "err", err, "invite_id", res.ID)
	}
}

// tenantDisplayName resolves the tenant's name for invite copy; empty when
// the lookup fails or projectadmin.MailSafeName refuses the name (callers
// fall back to generic wording).
func (h *Handler) tenantDisplayName(ctx context.Context, tenantID int64) string {
	var name string
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		facts, qerr := sqlcgen.New(tx).GetTenantFacts(ctx, tenantID)
		if qerr != nil {
			return qerr
		}
		name = facts.Name
		return nil
	})
	if err != nil {
		return ""
	}
	return projectadmin.MailSafeName(name)
}

func (h *Handler) inviteAcceptURL(code string) string {
	base := strings.TrimRight(h.cfg.BaseURL, "/")
	return base + "/v1/control-panel/invite/accept?code=" + url.QueryEscape(code)
}

// roleExplanation is the extra invite-email paragraph explaining what the
// offered role can do, with a pointer to the help page's roles section
// (readable once the invitee has signed in).
func (h *Handler) roleExplanation(role string) string {
	base := strings.TrimRight(h.cfg.BaseURL, "/")
	helpLine := "\nMore on roles: " + base + "/v1/control-panel/help#roles"
	switch role {
	case roleInviteTenantMember:
		return "\nAs a tenant member you can sign in, but you cannot open Account Tenant pages. Ask the tenant owner for the admin role if you need to see Game Projects or players." + helpLine
	default:
		return "\nAs a tenant admin you manage the Game Projects, API keys, players, and settings of the Account Tenant. Only an owner can invite and remove teammates." + helpLine
	}
}

func tenantTeamPath(tenantID int64) string {
	return pathTenantsPrefix + strconv.FormatInt(tenantID, 10) + "/team"
}
