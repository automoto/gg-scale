package controlpanel

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/auditlog"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/verifycode"
)

var (
	errInvalidInviteEmail = errors.New("control panel: invalid invite email")
	errInvalidInviteRole  = errors.New("control panel: invalid invite role")
	errInviteExists       = errors.New("control panel: open invite exists")
	errInviteNotFound     = errors.New("control panel: invite not found")
	errInviteExpired      = errors.New("control panel: invite expired")
	errCannotRemoveSelf   = errors.New("control panel: cannot remove yourself")
	errLastOwner          = errors.New("control panel: last owner")
	errInvalidGrantRole   = errors.New("control panel: role is not grantable")
	errMemberNotInTenant  = errors.New("control panel: user is not a member of this tenant")
)

// msgInviteLastOwner is shown when the last owner tries to accept an invite,
// which would change their role.
const msgInviteLastOwner = "You are the last owner of this Account Tenant, so you cannot accept an invite that changes your role."

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return strings.Contains(err.Error(), "23505")
}

// inviteTeammateInput is the validated input for the create-invite handler.
type inviteTeammateInput struct {
	Email     string
	Role      string
	TenantID  *int64
	InvitedBy int64
}

type inviteResult struct {
	ID        int64
	Email     string
	Role      string
	Code      string
	ExpiresAt time.Time
}

// validateInviteInput checks the role/tenant/email triple without DB I/O so
// it can be exercised by unit tests.
func validateInviteInput(in inviteTeammateInput) error {
	if !validControlPanelEmail(normalizeEmail(in.Email)) {
		return errInvalidInviteEmail
	}
	if !validInviteRole(in.Role) {
		return errInvalidInviteRole
	}
	if in.Role == roleInvitePlatformAdmin && in.TenantID != nil {
		return errInvalidInviteRole
	}
	if in.Role != roleInvitePlatformAdmin && in.TenantID == nil {
		return errInvalidInviteRole
	}
	return nil
}

// createInvite mints a new code, persists the row, and returns the
// plaintext code so the caller can email it. The plaintext is never stored.
func (h *Handler) createInvite(ctx context.Context, in inviteTeammateInput) (inviteResult, error) {
	if err := validateInviteInput(in); err != nil {
		return inviteResult{}, err
	}
	email := normalizeEmail(in.Email)

	code, err := verifycode.GenerateInviteCode()
	if err != nil {
		return inviteResult{}, fmt.Errorf("invite code: %w", err)
	}
	codeHash := verifycode.HashToken(code)
	expiresAt := h.now().Add(verifycode.InviteTTL)

	var row sqlcgen.CreateControlPanelInvitationRow
	err = h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.EndExpiredControlPanelInvitation(ctx, sqlcgen.EndExpiredControlPanelInvitationParams{
			Email: email, TenantID: in.TenantID, Now: pgtype.Timestamptz{Time: h.now(), Valid: true},
		}); err != nil {
			return err
		}
		r, qerr := q.CreateControlPanelInvitation(ctx, sqlcgen.CreateControlPanelInvitationParams{
			Email:           email,
			TenantID:        in.TenantID,
			Role:            in.Role,
			CodeHash:        codeHash,
			ExpiresAt:       pgtype.Timestamptz{Time: expiresAt, Valid: true},
			InvitedByUserID: in.InvitedBy,
		})
		if qerr != nil {
			return qerr
		}
		row = r
		return auditlog.WritePlatform(ctx, tx, in.InvitedBy, "control_panel.invite.create", strconv.FormatInt(r.ID, 10), map[string]any{
			"email": email,
			"role":  in.Role,
		})
	})
	if err != nil {
		if isUniqueViolation(err) {
			return inviteResult{}, errInviteExists
		}
		return inviteResult{}, err
	}
	return inviteResult{
		ID:        row.ID,
		Email:     email,
		Role:      in.Role,
		Code:      code,
		ExpiresAt: row.ExpiresAt.Time,
	}, nil
}

// listTenantTeam returns members + pending invites for a tenant.
func (h *Handler) listTenantTeam(ctx context.Context, tenantID int64) ([]TeamMemberView, []PendingInviteView, error) {
	var (
		members []TeamMemberView
		pending []PendingInviteView
	)
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		mrows, err := q.ListControlPanelMembersForTenant(ctx, tenantID)
		if err != nil {
			return fmt.Errorf("list members: %w", err)
		}
		for _, m := range mrows {
			member := TeamMemberView{
				MembershipID:    m.MembershipID,
				UserID:          m.UserID,
				Email:           m.Email,
				Role:            m.Role,
				IsPlatformAdmin: m.IsPlatformAdmin,
				LastLoginAt:     m.LastLoginAt.Time,
				JoinedAt:        m.CreatedAt.Time,
			}
			if h.rbac != nil {
				member.FleetOperator, _ = h.rbac.HasControlPanelRole(m.UserID, tenantID, rbac.RoleFleetOperator)
			}
			members = append(members, member)
		}
		prows, err := q.ListControlPanelInvitationsForTenant(ctx, &tenantID)
		if err != nil {
			return fmt.Errorf("list invites: %w", err)
		}
		for _, p := range prows {
			pending = append(pending, PendingInviteView{
				ID:          p.ID,
				Email:       p.Email,
				Role:        p.Role,
				InvitedByID: p.InvitedByUserID,
				ExpiresAt:   p.ExpiresAt.Time,
				CreatedAt:   p.CreatedAt.Time,
			})
		}
		return nil
	})
	return members, pending, err
}

// listPlatformTeam returns platform admins + pending platform admin invites.
func (h *Handler) listPlatformTeam(ctx context.Context) ([]TeamMemberView, []PendingInviteView, error) {
	var (
		admins  []TeamMemberView
		pending []PendingInviteView
	)
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		arows, err := q.ListPlatformAdmins(ctx)
		if err != nil {
			return fmt.Errorf("list platform admins: %w", err)
		}
		for _, a := range arows {
			admins = append(admins, TeamMemberView{
				UserID:          a.UserID,
				Email:           a.Email,
				Role:            roleInvitePlatformAdmin,
				IsPlatformAdmin: true,
				LastLoginAt:     a.LastLoginAt.Time,
				JoinedAt:        a.CreatedAt.Time,
			})
		}
		prows, err := q.ListPlatformAdminInvitations(ctx)
		if err != nil {
			return fmt.Errorf("list platform invites: %w", err)
		}
		for _, p := range prows {
			pending = append(pending, PendingInviteView{
				ID:          p.ID,
				Email:       p.Email,
				Role:        p.Role,
				InvitedByID: p.InvitedByUserID,
				ExpiresAt:   p.ExpiresAt.Time,
				CreatedAt:   p.CreatedAt.Time,
			})
		}
		return nil
	})
	return admins, pending, err
}

// revokeInvite marks an invite revoked. Caller must have already verified
// that the actor is allowed to revoke this invite (platform admin always,
// tenant admin only if the invite's tenant matches).
func (h *Handler) revokeInvite(ctx context.Context, actorID, tenantID, inviteID int64) error {
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		n, err := sqlcgen.New(tx).RevokeControlPanelInvitation(ctx, sqlcgen.RevokeControlPanelInvitationParams{
			ID:       inviteID,
			TenantID: &tenantID,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return errInviteNotFound
		}
		return auditlog.WritePlatform(ctx, tx, actorID, "control_panel.invite.revoke", strconv.FormatInt(inviteID, 10), nil)
	})
}

// revokePlatformInvite marks a platform-admin invite revoked. The caller must
// be a platform admin.
func (h *Handler) revokePlatformInvite(ctx context.Context, actorID, inviteID int64) error {
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		n, err := sqlcgen.New(tx).RevokePlatformAdminInvitation(ctx, inviteID)
		if err != nil {
			return err
		}
		if n == 0 {
			return errInviteNotFound
		}
		return auditlog.WritePlatform(ctx, tx, actorID, "control_panel.invite.revoke", strconv.FormatInt(inviteID, 10), nil)
	})
}

// removeMember deletes a tenant membership and revokes the open invites that
// the member made for the tenant. Refuses to remove the actor's
// own row — the SQL WHERE clause folds the self-check into a single
// statement so we don't have to scan every member row to enforce it.
func (h *Handler) removeMember(ctx context.Context, actorID int64, tenantID, membershipID int64) error {
	err := h.pool.BootstrapQ(h.tenantWrites.Context(ctx, tenantID), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		// The membership before the tenant, as in a write of the member:
		// guardTenantWrites locks the membership, then the write can lock the
		// tenant. A missing row is found again below.
		if _, err := tx.Exec(ctx, `
SELECT id FROM control_panel_memberships
WHERE id = $1 AND tenant_id = $2 AND control_panel_user_id <> $3
FOR UPDATE`, membershipID, tenantID, actorID); err != nil {
			return err
		}
		if err := lockTenantOwners(ctx, tx, tenantID); err != nil {
			return err
		}
		var targetUserID int64
		var targetRole string
		err := tx.QueryRow(ctx, `
SELECT control_panel_user_id, role
FROM control_panel_memberships
WHERE id = $1
  AND tenant_id = $2
  AND control_panel_user_id <> $3`,
			membershipID, tenantID, actorID).Scan(&targetUserID, &targetRole)
		if errors.Is(err, pgx.ErrNoRows) {
			return errCannotRemoveSelf
		}
		if err != nil {
			return err
		}
		if targetRole == roleOwner {
			if err := requireOtherOwner(ctx, tx, tenantID, membershipID); err != nil {
				return err
			}
		}
		if h.rbac != nil {
			if err := h.rbac.RemoveControlPanelRolesTx(ctx, tx, targetUserID, tenantID); err != nil {
				return fmt.Errorf("rbac remove membership: %w", err)
			}
		}
		n, err := q.DeleteControlPanelMembershipUnlessSelf(ctx, sqlcgen.DeleteControlPanelMembershipUnlessSelfParams{
			ID:          membershipID,
			TenantID:    tenantID,
			ActorUserID: actorID,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			// Either the row doesn't exist or it's the actor's own — the
			// caller treats both as "refused". GetControlPanelMembership
			// would disambiguate but the control panel surfaces either with
			// the same message.
			return errCannotRemoveSelf
		}
		// An invite to a second address would let the member come back.
		if err := q.RevokeOpenTenantInvitationsByInviter(ctx, sqlcgen.RevokeOpenTenantInvitationsByInviterParams{
			InvitedByUserID: targetUserID,
			TenantID:        tenantID,
		}); err != nil {
			return err
		}
		return auditlog.WritePlatform(ctx, tx, actorID, "control_panel.membership.remove", strconv.FormatInt(membershipID, 10), map[string]any{"tenant_id": tenantID})
	})
	if err != nil {
		return err
	}
	h.reloadRBACPolicy(ctx)
	return nil
}

// lockTenantOwners makes membership changes that can drop an owner run one at
// a time in a tenant, so two of them cannot each leave the other as the last
// owner. NO KEY UPDATE does not block the foreign-key checks of other writes.
// Row security lets a transaction lock only the tenant of app.tenant_id, and
// a lock that finds no row is no error in Postgres.
func lockTenantOwners(ctx context.Context, tx pgx.Tx, tenantID int64) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, strconv.FormatInt(tenantID, 10)); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `SELECT id FROM tenants WHERE id = $1 FOR NO KEY UPDATE`, tenantID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("control panel: lock tenant %d: %w", tenantID, pgx.ErrNoRows)
	}
	return nil
}

// requireOtherOwner returns errLastOwner when membershipID is the tenant's
// only owner. Call it after lockTenantOwners.
func requireOtherOwner(ctx context.Context, tx pgx.Tx, tenantID, membershipID int64) error {
	var otherOwners int
	if err := tx.QueryRow(ctx, `
SELECT count(*)
FROM control_panel_memberships
WHERE tenant_id = $1
  AND role = 'owner'
  AND id <> $2`, tenantID, membershipID).Scan(&otherOwners); err != nil {
		return err
	}
	if otherOwners == 0 {
		return errLastOwner
	}
	return nil
}

// setTeamMemberRole grants or revokes an à-la-carte control panel role (e.g.
// fleet_operator) on a tenant member, alongside their membership role. Only
// roles in rbac.GrantableControlPanelRole are accepted; the target must be an
// existing member of the tenant.
func (h *Handler) setTeamMemberRole(ctx context.Context, actorID, tenantID, targetUserID int64, role string, grant bool) error {
	if !rbac.GrantableControlPanelRole(role) {
		return errInvalidGrantRole
	}
	if h.rbac == nil {
		return errors.New(msgControlPanelPoolNeeded)
	}
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM control_panel_memberships WHERE tenant_id = $1 AND control_panel_user_id = $2)`,
			tenantID, targetUserID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return errMemberNotInTenant
		}
		if grant {
			if err := h.rbac.AddControlPanelRoleTx(ctx, tx, targetUserID, tenantID, role); err != nil {
				return fmt.Errorf("rbac grant role: %w", err)
			}
		} else if err := h.rbac.RemoveControlPanelRoleTx(ctx, tx, targetUserID, tenantID, role); err != nil {
			return fmt.Errorf("rbac revoke role: %w", err)
		}
		action := "control_panel.member.role_revoke"
		if grant {
			action = "control_panel.member.role_grant"
		}
		return auditlog.WritePlatform(ctx, tx, actorID, action, strconv.FormatInt(targetUserID, 10), map[string]any{
			"role":      role,
			"tenant_id": tenantID,
		})
	})
	if err != nil {
		return err
	}
	h.reloadRBACPolicy(ctx)
	return nil
}
