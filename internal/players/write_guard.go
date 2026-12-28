package players

import (
	"context"
	"crypto/sha256"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// guardAccountWrites checks the account session again in each transaction of
// a request. It is for each request that writes with a session: the first
// check runs before the body arrives, and a password reset can end the session
// in between.
func (h *Handler) guardAccountWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(h.withLiveAccountSession(r)))
	})
}

// withLiveAccountSession makes each transaction of the context need the
// session of the request. The check locks the row of the account, so the
// transactions of one account run one at a time. accountWrites makes them wait
// for that without a connection.
func (h *Handler) withLiveAccountSession(r *http.Request) context.Context {
	c, err := r.Cookie(accountSessionCookieName)
	if err != nil {
		return r.Context()
	}
	hash := sha256.Sum256([]byte(c.Value))
	var account any = hash
	if sess, err := h.accountSessionFromRequest(r); err == nil {
		account = sess.AccountID // One person can have many sessions.
	}
	return db.WithTxCheck(h.accountWrites.Context(r.Context(), account), func(ctx context.Context, tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.LockPlayerAccountOfSession(ctx, hash[:]); err != nil {
			return err
		}
		live, err := q.IsLivePlayerAccountSession(ctx, hash[:])
		if err != nil {
			return err
		}
		if !live {
			return db.ErrAccessEnded
		}
		return nil
	})
}
