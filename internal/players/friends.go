package players

// Player-site friends UI, operating on the global account session. Friends are
// account-to-account. Actions are plain
// form POSTs that redirect back to the friends page — matching the rest of the
// player site, which does not load HTMX/JS assets.

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/webutil"
)

const friendsPath = accountBasePath + "/friends"

// friendRequestSentFlash is shown whether or not the target exists, so the
// form can't be used to enumerate which emails / display names have an
// account. No email is sent — friend requests only reach existing gg-scale
// accounts in-app — so the copy must not imply a delivery. Inviting someone
// who has no account is the game admin's player-invite flow, not friends.
const friendRequestSentFlash = "If an account matches, your friend request will appear in their friends list. " +
	"No email is sent — ask friends without a GG Scale account to join through the game first."

var (
	errFriendTargetNotFound = errors.New("players: no account matches that email or name")
	errFriendAmbiguous      = errors.New("players: multiple accounts share that display name — use an email")
	errFriendSelfTarget     = errors.New("players: cannot friend yourself")
)

func (h *Handler) friendsPage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.accountSessionFromRequest(r)
	if !ok {
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	}
	flash, flashErr := flashFromRequest(r)
	view := FriendsView{AccountEmail: sess.Email, CSRFToken: h.csrf(r), Flash: flash, FlashError: flashErr}
	err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		var e error
		view.Accepted, e = h.loadFriendGroup(r.Context(), tx, sess.AccountID, "accepted")
		if e != nil {
			return e
		}
		view.IncomingPending, e = h.loadIncomingPending(r.Context(), tx, sess.AccountID)
		if e != nil {
			return e
		}
		view.OutgoingPending, e = h.loadOutgoingPending(r.Context(), tx, sess.AccountID)
		if e != nil {
			return e
		}
		view.Blocked, e = h.loadFriendGroup(r.Context(), tx, sess.AccountID, "blocked")
		return e
	})
	if err != nil {
		webutil.InternalError(w, "friends page", err)
		return
	}
	webutil.Render(r, w, FriendsPage(view))
}

// loadFriendGroup returns the "other" account in each edge of the given status
// (accepted/blocked), enriched with display name. Only an accepted friend
// also gets the email.
func (h *Handler) loadFriendGroup(ctx context.Context, tx pgx.Tx, me uuid.UUID, status string) ([]FriendRow, error) {
	q := sqlcgen.New(tx)
	mePg := toPgUUID(me)
	rows, err := q.ListFriendsByStatusForAccount(ctx, sqlcgen.ListFriendsByStatusForAccountParams{
		Me: mePg, Status: status, Cursor: 0, RowLimit: 500,
	})
	if err != nil {
		return nil, err
	}
	return h.enrichEdges(ctx, tx, mePg, rows, status == "accepted")
}

func (h *Handler) loadIncomingPending(ctx context.Context, tx pgx.Tx, me uuid.UUID) ([]FriendRow, error) {
	// Incoming = pending edges where I am the "to" side.
	q := sqlcgen.New(tx)
	mePg := toPgUUID(me)
	rows, err := q.ListFriendsByStatusForAccount(ctx, sqlcgen.ListFriendsByStatusForAccountParams{
		Me: mePg, Status: "pending", Cursor: 0, RowLimit: 500,
	})
	if err != nil {
		return nil, err
	}
	var incoming []sqlcgen.FriendEdge
	for _, row := range rows {
		if row.ToAccountID == mePg {
			incoming = append(incoming, row)
		}
	}
	return h.enrichEdges(ctx, tx, mePg, incoming, true)
}

func (h *Handler) loadOutgoingPending(ctx context.Context, tx pgx.Tx, me uuid.UUID) ([]FriendRow, error) {
	q := sqlcgen.New(tx)
	mePg := toPgUUID(me)
	rows, err := q.ListFriendsByStatusForAccount(ctx, sqlcgen.ListFriendsByStatusForAccountParams{
		Me: mePg, Status: "pending", Cursor: 0, RowLimit: 500,
	})
	if err != nil {
		return nil, err
	}
	var outgoing []sqlcgen.FriendEdge
	for _, row := range rows {
		if row.FromAccountID == mePg {
			outgoing = append(outgoing, row)
		}
	}
	return h.enrichEdges(ctx, tx, mePg, outgoing, false)
}

// enrichEdges adds the display name of the other account in each edge, and
// its email when withEmail is set. A game client can send a friend request or
// a block to any player of its game, so only an accepted friend and an
// incoming request may carry the email.
func (h *Handler) enrichEdges(ctx context.Context, tx pgx.Tx, me pgtype.UUID, rows []sqlcgen.FriendEdge, withEmail bool) ([]FriendRow, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	q := sqlcgen.New(tx)
	others := make([]pgtype.UUID, 0, len(rows))
	for _, row := range rows {
		other := row.ToAccountID
		if other == me {
			other = row.FromAccountID
		}
		others = append(others, other)
	}
	idRows, err := q.ListAccountIdentities(ctx, others)
	if err != nil {
		return nil, err
	}
	idMap := map[pgtype.UUID]sqlcgen.ListAccountIdentitiesRow{}
	for _, ir := range idRows {
		idMap[ir.ID] = ir
	}
	out := make([]FriendRow, 0, len(rows))
	for i := range rows {
		fr := FriendRow{AccountID: uuid.UUID(others[i].Bytes).String()}
		if ir, ok := idMap[others[i]]; ok {
			if withEmail {
				fr.Email = ir.Email
			}
			if ir.DisplayName != nil {
				fr.DisplayName = *ir.DisplayName
			}
		}
		out = append(out, fr)
	}
	return out, nil
}

// POST /account/friends/request — by email or display name.
func (h *Handler) friendRequest(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.accountSessionFromRequest(r)
	if !ok {
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	target := strings.TrimSpace(r.Form.Get("target"))
	if target == "" {
		redirectFlash(w, r, friendsPath, flashFriendTargetEmpty)
		return
	}
	err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		toAcc, rerr := h.resolveFriendTarget(r.Context(), tx, target)
		if rerr != nil {
			return rerr
		}
		mePg := toPgUUID(sess.AccountID)
		if toAcc == mePg {
			return errFriendSelfTarget
		}
		if _, berr := q.IsBlockedBetweenAccounts(r.Context(), sqlcgen.IsBlockedBetweenAccountsParams{A: mePg, B: toAcc}); berr == nil {
			return errFriendTargetNotFound // don't reveal the block
		} else if !errors.Is(berr, pgx.ErrNoRows) {
			return berr
		}
		if _, rerr := q.RequestFriendByAccount(r.Context(), sqlcgen.RequestFriendByAccountParams{
			FromAccountID: mePg, ToAccountID: toAcc,
		}); rerr != nil && !errors.Is(rerr, pgx.ErrNoRows) {
			return rerr
		}
		return nil
	})
	switch {
	case errors.Is(err, errFriendTargetNotFound):
		// Uniform with the success path so a caller can't probe which emails /
		// display names have an account (and a block stays hidden).
		redirectFlash(w, r, friendsPath, flashFriendRequestSent)
	case errors.Is(err, errFriendAmbiguous):
		redirectFlash(w, r, friendsPath, flashFriendAmbiguous)
	case errors.Is(err, errFriendSelfTarget):
		redirectFlash(w, r, friendsPath, flashFriendSelf)
	case err != nil:
		webutil.InternalError(w, "friend request", err)
	default:
		redirectFlash(w, r, friendsPath, flashFriendRequestSent)
	}
}

func (h *Handler) resolveFriendTarget(ctx context.Context, tx pgx.Tx, target string) (pgtype.UUID, error) {
	q := sqlcgen.New(tx)
	if strings.Contains(target, "@") {
		id, err := q.FindAccountIDByEmail(ctx, strings.ToLower(target))
		if errors.Is(err, pgx.ErrNoRows) {
			return pgtype.UUID{}, errFriendTargetNotFound
		}
		return id, err
	}
	ids, err := q.FindAccountIDsByDisplayName(ctx, ptrString(target))
	if err != nil {
		return pgtype.UUID{}, err
	}
	switch len(ids) {
	case 0:
		return pgtype.UUID{}, errFriendTargetNotFound
	case 1:
		return ids[0].ID, nil
	default:
		return pgtype.UUID{}, errFriendAmbiguous
	}
}

// POST /account/friends/{accountID}/{action}
func (h *Handler) friendAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := h.accountSessionFromRequest(r)
		if !ok {
			http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
			return
		}
		if !webutil.ParseForm(w, r) {
			return
		}
		otherID, perr := uuid.Parse(chi.URLParam(r, "accountID"))
		if perr != nil {
			redirectFlash(w, r, friendsPath, flashFriendUnknown)
			return
		}
		me := toPgUUID(sess.AccountID)
		other := toPgUUID(otherID)
		if me == other {
			redirectFlash(w, r, friendsPath, flashFriendNotAllowed)
			return
		}
		code, err := h.applyFriendAction(r.Context(), action, me, other)
		if err != nil {
			webutil.InternalError(w, "friend action", err)
			return
		}
		redirectFlash(w, r, friendsPath, code)
	}
}

func (h *Handler) applyFriendAction(ctx context.Context, action string, me, other pgtype.UUID) (flashCode, error) {
	var flash flashCode
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		switch action {
		case "accept", "reject":
			// Only a pending incoming request (other→me) may be accepted or
			// rejected. The query enforces this for both this path and the JSON
			// path, so a blocked user cannot turn the block into a friendship.
			newStatus := "accepted"
			flash = flashFriendAdded
			if action == "reject" {
				newStatus = "rejected"
				flash = flashFriendDeclined
			}
			n, err := q.ResolvePendingFriendEdge(ctx, sqlcgen.ResolvePendingFriendEdgeParams{
				FromAccountID: other, ToAccountID: me, Status: newStatus,
			})
			if err != nil {
				return err
			}
			if n == 0 {
				flash = flashFriendRequestGone
			}
			return nil
		case "unfriend":
			flash = flashFriendRemoved
			_, e := q.DeleteFriendEdgeByAccount(ctx, sqlcgen.DeleteFriendEdgeByAccountParams{Me: me, Other: other})
			return e
		case "block":
			flash = flashFriendBlocked
			_, _ = q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
				FromAccountID: other, ToAccountID: me, Status: "accepted",
			})
			_, _ = q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
				FromAccountID: other, ToAccountID: me, Status: "pending",
			})
			return q.UpsertFriendEdgeStatusByAccount(ctx, sqlcgen.UpsertFriendEdgeStatusByAccountParams{
				FromAccountID: me, ToAccountID: other, Status: "blocked",
			})
		case "unblock":
			flash = flashFriendUnblocked
			_, e := q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
				FromAccountID: me, ToAccountID: other, Status: "blocked",
			})
			return e
		default:
			flash = ""
			return nil
		}
	})
	return flash, err
}

func ptrString(s string) *string { return &s }
