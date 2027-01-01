package controlpanel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	roleMember = "member"
	roleAdmin  = "admin"
	roleOwner  = "owner"
)

var (
	errInvalidCredentials = errors.New("control panel: invalid credentials")
	errLockedAccount      = errors.New("control panel: account locked")
)

type contextKey string

const sessionContextKey contextKey = "control-panel-session"

type controlPanelUser struct {
	ID              int64
	Email           string
	IsPlatformAdmin bool
	// SessionEpoch is the epoch that a sign-in read with its proof. It is not
	// set on the user of a session.
	SessionEpoch int32
}

type controlPanelSession struct {
	ID        int64
	User      controlPanelUser
	CSRFToken string
	ExpiresAt time.Time
	// HasPassword is false for a user who signs in only through a provider.
	HasPassword bool
}

func contextWithSession(ctx context.Context, session controlPanelSession) context.Context {
	return context.WithValue(ctx, sessionContextKey, session)
}

func sessionFromContext(ctx context.Context) (controlPanelSession, bool) {
	session, ok := ctx.Value(sessionContextKey).(controlPanelSession)
	return session, ok
}

const navFactsContextKey contextKey = "control-panel-nav-facts"

// navFacts are request-scoped chrome facts derived once per request so nav
// rendering does not depend on which AppNav flags a page's view remembers to
// set.
type navFacts struct {
	IsPlatformAdmin bool
	PluginsEnabled  bool
	// ReleaseEnabled shows the link of the operator release page.
	ReleaseEnabled bool
}

// sessionContext installs the session and the nav facts every authenticated
// render path needs. requireSession is the only production caller.
func (h *Handler) sessionContext(ctx context.Context, session controlPanelSession) context.Context {
	ctx = contextWithSession(ctx, session)
	return context.WithValue(ctx, navFactsContextKey, navFacts{
		IsPlatformAdmin: session.User.IsPlatformAdmin,
		PluginsEnabled:  h.pluginInfo != nil,
		ReleaseEnabled:  h.operatorRelease != nil,
	})
}

func navFactsFromContext(ctx context.Context) navFacts {
	facts, _ := ctx.Value(navFactsContextKey).(navFacts)
	return facts
}

func (h *Handler) controlPanelQ(ctx context.Context, controlPanelUserID int64, fn func(pgx.Tx) error) error {
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.control_panel_user_id', $1, true)", stringFromInt(controlPanelUserID)); err != nil {
			return fmt.Errorf("set app.control_panel_user_id: %w", err)
		}
		return fn(tx)
	})
}

func (h *Handler) listTenants(ctx context.Context, user controlPanelUser) ([]TenantView, error) {
	var tenants []TenantView
	err := h.controlPanelQ(ctx, user.ID, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if user.IsPlatformAdmin {
			rows, err := q.ListControlPanelTenantsForPlatformAdmin(ctx)
			if err != nil {
				return fmt.Errorf("list platform tenants: %w", err)
			}
			tenants = make([]TenantView, 0, len(rows))
			for _, row := range rows {
				tenants = append(tenants, tenantView(row.ID, row.Name, row.Role, row.CreatedAt.Time))
			}
			return nil
		}

		rows, err := q.ListControlPanelTenantsForUser(ctx, user.ID)
		if err != nil {
			return fmt.Errorf("list user tenants: %w", err)
		}
		tenants = make([]TenantView, 0, len(rows))
		for _, row := range rows {
			tenants = append(tenants, tenantView(row.ID, row.Name, row.Role, row.CreatedAt.Time))
		}
		return nil
	})
	return tenants, err
}

func tenantView(id int64, name, role string, createdAt time.Time) TenantView {
	return TenantView{ID: id, Name: name, Role: role, CreatedAt: createdAt}
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func validControlPanelEmail(email string) bool {
	// Shared validator: enforces the RFC 5321 254-byte cap (so an oversized
	// address can never reach the durable job queue), rejects display-name
	// forms, and normalises the domain.
	_, err := webutil.ValidateEmail(email)
	return err == nil
}
