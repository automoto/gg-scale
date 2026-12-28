package controlpanel

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// guardWrites checks the session again in each transaction of a request that
// can write. The first check runs before the body arrives, and the client
// decides when it sends the body.
func (h *Handler) guardWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := sessionFromContext(r.Context())
		if ok && canWrite(r) {
			r = r.WithContext(h.withLiveSession(r.Context(), session))
		}
		next.ServeHTTP(w, r)
	})
}

// withLiveSession makes each transaction of the context need the session. A GET
// that writes, such as the return from a sign-in provider, calls it directly.
// The check locks the row of the user, so the transactions of one user run one
// at a time. userWrites makes them wait for that without a connection.
func (h *Handler) withLiveSession(ctx context.Context, session controlPanelSession) context.Context {
	return db.WithTxCheck(h.userWrites.Context(ctx, session.User.ID), func(ctx context.Context, tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.LockControlPanelUser(ctx, session.User.ID); err != nil {
			return err
		}
		live, err := q.IsLiveControlPanelSession(ctx, sqlcgen.IsLiveControlPanelSessionParams{
			SessionID: session.ID, IsPlatformAdmin: session.User.IsPlatformAdmin,
		})
		if err != nil {
			return err
		}
		if !live {
			return db.ErrAccessEnded
		}
		return nil
	})
}

// guardTenantWrites adds the team role to guardWrites. The role can go down
// while the body arrives, and the Casbin policy of this process can be some
// seconds old after a change on another one.
func guardTenantWrites(r *http.Request, user controlPanelUser, tenantID int64, minRole string) *http.Request {
	if user.IsPlatformAdmin || !canWrite(r) {
		return r
	}
	return r.WithContext(db.WithTxCheck(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		role, err := sqlcgen.New(tx).LockControlPanelMembership(ctx, sqlcgen.LockControlPanelMembershipParams{
			UserID: user.ID, TenantID: tenantID,
		})
		if err != nil {
			return accessError(err)
		}
		if !roleReaches(role, minRole) {
			return db.ErrAccessEnded
		}
		return nil
	}))
}

// roleReaches reports whether role has at least the rights of minRole.
func roleReaches(role, minRole string) bool {
	order := []string{roleMember, roleAdmin, roleOwner}
	return slices.Index(order, role) >= slices.Index(order, minRole)
}

func canWrite(r *http.Request) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
}

func accessError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return db.ErrAccessEnded
	}
	return err
}
