package controlpanel

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// guardWrites checks the session again in each transaction of a request that
// can write. The first check runs before the body arrives, and the client
// decides when it sends the body.
func guardWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := sessionFromContext(r.Context())
		if ok && canWrite(r) {
			r = r.WithContext(withLiveSession(r.Context(), session))
		}
		next.ServeHTTP(w, r)
	})
}

// withLiveSession makes each transaction of the context need the session. A GET
// that writes, such as the return from a sign-in provider, calls it directly.
func withLiveSession(ctx context.Context, session controlPanelSession) context.Context {
	return db.WithTxCheck(ctx, func(ctx context.Context, tx pgx.Tx) error {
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

// guardTenantWrites adds the team membership to guardWrites. The Casbin policy
// of this process can be some seconds old after a remove on another one.
func guardTenantWrites(r *http.Request, user controlPanelUser, tenantID int64) *http.Request {
	if user.IsPlatformAdmin || !canWrite(r) {
		return r
	}
	return r.WithContext(db.WithTxCheck(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		_, err := sqlcgen.New(tx).LockControlPanelMembership(ctx, sqlcgen.LockControlPanelMembershipParams{
			UserID: user.ID, TenantID: tenantID,
		})
		return accessError(err)
	}))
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
