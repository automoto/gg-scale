package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/playerauth"
)

// Friends are between GLOBAL player_accounts. The JSON API caller is an
// player with a session; the operation resolves the caller's linked account
// (403 if the player is anonymous / unlinked) and the target player's
// account, then works on account-to-account edges.

var (
	errFriendIllegalTransition = errors.New("friend: illegal status transition")
	errNoAccount               = errors.New("friend: caller has no linked account")
	errTargetNoAccount         = errors.New("friend: target has no linked account")
	errFriendBlocked           = errors.New("friend: interaction blocked")
	errFriendSelf              = errors.New("friend: cannot friend self")
)

// A player gets the link in two ways: its own verify of an address that has
// no player account, or an invite from the studio for an account that exists.
const linkAccountMsg = "this player has no GG Scale account link: verify an email address that has no GG Scale account, or ask the studio of this game for an invite"

type friendPresence struct {
	Status    string  `json:"status" example:"online"`
	SessionID *string `json:"session_id" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
}

type friendEntry struct {
	ID          int64           `json:"id" example:"12"`
	AccountID   string          `json:"account_id" example:"6f9619ff-8b86-4d01-b42d-00cf4fc964ff"`
	PlayerID    *int64          `json:"player_id,omitempty" example:"87"`
	Status      string          `json:"status" example:"accepted"`
	Email       *string         `json:"email,omitempty" example:"friend@example.com" doc:"Set only for an accepted friend whose player account has a linked player in this project that is not disabled."`
	DisplayName *string         `json:"display_name,omitempty" example:"PlayerTwo"`
	Presence    *friendPresence `json:"presence,omitempty"`
	CreatedAt   string          `json:"created_at" example:"2026-01-02T15:04:05Z"`
	UpdatedAt   string          `json:"updated_at" example:"2026-01-02T15:04:05Z"`
}

// callerAccount resolves the linked account UUID for the current player.
// Returns errNoAccount when the player is anonymous / unlinked.
func callerAccount(ctx context.Context, tx pgx.Tx, playerID int64) (pgtype.UUID, error) {
	acc, err := sqlcgen.New(tx).GetPlayerLinkedAccountID(ctx, playerID)
	if err != nil {
		return pgtype.UUID{}, err
	}
	if !acc.Valid {
		return pgtype.UUID{}, errNoAccount
	}
	return acc, nil
}

// targetAccount resolves the linked account UUID of a player that the caller
// names by id. A player of another project is the same as an unknown id. The
// project is that of the session, because an API key can be for all projects.
func targetAccount(ctx context.Context, tx pgx.Tx, playerID int64) (pgtype.UUID, error) {
	projectID, _ := playerauth.ProjectIDFromContext(ctx)
	acc, err := sqlcgen.New(tx).GetProjectPlayerLinkedAccountID(ctx, sqlcgen.GetProjectPlayerLinkedAccountIDParams{
		ID: playerID, ProjectID: projectID,
	})
	if err != nil {
		return pgtype.UUID{}, err
	}
	if !acc.Valid {
		return pgtype.UUID{}, errTargetNoAccount
	}
	return acc, nil
}

type friendTargetInput struct {
	PlayerID int64 `path:"player_id" minimum:"1" example:"87"`
}

// friendAccountInput names the other person by the account_id of the friends
// list. The list can hold a person who has no player in this project.
type friendAccountInput struct {
	AccountID string `path:"account_id" example:"6f9619ff-8b86-4d01-b42d-00cf4fc964ff"`
}

type friendStatusResult struct {
	Status string `json:"status" example:"requested"`
}

type friendStatusOutput struct {
	Body friendStatusResult
}

type friendsListInput struct {
	Status string `query:"status" example:"accepted"`
	Limit  string `query:"limit" example:"50"`
	Cursor string `query:"cursor" example:"104"`
}

type friendsListResult struct {
	Items      []friendEntry `json:"items"`
	NextCursor string        `json:"next_cursor" example:"104"`
}

type friendsListOutput struct {
	Body friendsListResult
}

func registerFriendRoutes(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID: "listFriends",
		Method:      http.MethodGet,
		Path:        "/v1/friends",
		Summary:     "List the caller's friends by status",
		Tags:        []string{"Friends & Presence"},
		Security:    playerSecurity,
	}, friendsList(d))

	huma.Register(api, huma.Operation{
		OperationID: "requestFriend",
		Method:      http.MethodPost,
		Path:        "/v1/friends/{player_id}/request",
		Summary:     "Send a friend request",
		Tags:        []string{"Friends & Presence"},
		Security:    playerSecurity,
	}, friendRequest(d))

	huma.Register(api, huma.Operation{
		OperationID: "acceptFriend",
		Method:      http.MethodPost,
		Path:        "/v1/friends/{player_id}/accept",
		Summary:     "Accept a friend request",
		Tags:        []string{"Friends & Presence"},
		Security:    playerSecurity,
	}, friendAccept(d))

	huma.Register(api, huma.Operation{
		OperationID: "rejectFriend",
		Method:      http.MethodPost,
		Path:        "/v1/friends/{player_id}/reject",
		Summary:     "Reject a friend request",
		Tags:        []string{"Friends & Presence"},
		Security:    playerSecurity,
	}, friendReject(d))

	huma.Register(api, huma.Operation{
		OperationID: "blockFriend",
		Method:      http.MethodPost,
		Path:        "/v1/friends/{player_id}/block",
		Summary:     "Block a player",
		Tags:        []string{"Friends & Presence"},
		Security:    playerSecurity,
	}, friendBlock(d))

	huma.Register(api, huma.Operation{
		OperationID: "unblockFriend",
		Method:      http.MethodPost,
		Path:        "/v1/friends/{player_id}/unblock",
		Summary:     "Unblock a player",
		Tags:        []string{"Friends & Presence"},
		Security:    playerSecurity,
	}, friendUnblock(d))

	huma.Register(api, huma.Operation{
		OperationID:   "deleteFriend",
		Method:        http.MethodDelete,
		Path:          "/v1/friends/{player_id}",
		Summary:       "Remove a friend",
		Tags:          []string{"Friends & Presence"},
		Security:      playerSecurity,
		DefaultStatus: http.StatusNoContent,
	}, friendDelete(d))

	huma.Register(api, huma.Operation{
		OperationID:   "deleteFriendByAccount",
		Method:        http.MethodDelete,
		Path:          "/v1/friends/accounts/{account_id}",
		Summary:       "Remove a friend by account_id, also one with no player in this project",
		Tags:          []string{"Friends & Presence"},
		Security:      playerSecurity,
		DefaultStatus: http.StatusNoContent,
	}, friendDeleteByAccount(d))

	huma.Register(api, huma.Operation{
		OperationID: "unblockFriendByAccount",
		Method:      http.MethodPost,
		Path:        "/v1/friends/accounts/{account_id}/unblock",
		Summary:     "Unblock a person by account_id, also one with no player in this project",
		Tags:        []string{"Friends & Presence"},
		Security:    playerSecurity,
	}, friendUnblockByAccount(d))
}

func friendRequest(d Deps) func(context.Context, *friendTargetInput) (*friendStatusOutput, error) {
	return func(ctx context.Context, in *friendTargetInput) (*friendStatusOutput, error) {
		toUser := in.PlayerID
		fromUser, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		if fromUser == toUser {
			return nil, huma.Error400BadRequest("cannot friend self")
		}

		var status string
		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			fromAcc, err := callerAccount(ctx, tx, fromUser)
			if err != nil {
				return err
			}
			toAcc, err := targetAccount(ctx, tx, toUser)
			if err != nil {
				return err
			}
			if fromAcc == toAcc {
				return errFriendSelf
			}
			// Block gate (either direction).
			if _, berr := q.IsBlockedBetweenAccounts(ctx, sqlcgen.IsBlockedBetweenAccountsParams{A: fromAcc, B: toAcc}); berr == nil {
				return errFriendBlocked
			} else if !errors.Is(berr, pgx.ErrNoRows) {
				return berr
			}
			row, err := q.RequestFriendByAccount(ctx, sqlcgen.RequestFriendByAccountParams{
				FromAccountID: fromAcc, ToAccountID: toAcc,
			})
			if err == nil {
				status = row.Status
				return nil
			}
			if errors.Is(err, pgx.ErrNoRows) {
				existing, gerr := q.GetFriendEdgeByAccount(ctx, sqlcgen.GetFriendEdgeByAccountParams{
					FromAccountID: fromAcc, ToAccountID: toAcc,
				})
				if gerr != nil {
					return gerr
				}
				status = existing.Status
				return nil
			}
			return err
		})
		switch {
		case errors.Is(err, errNoAccount):
			return nil, huma.Error403Forbidden(linkAccountMsg)
		case errors.Is(err, errTargetNoAccount), errors.Is(err, pgx.ErrNoRows), errors.Is(err, errFriendBlocked):
			// A block never reveals itself to the blockee: a blocked request is
			// indistinguishable from one to a non-existent target.
			return nil, huma.Error404NotFound("target not found")
		case errors.Is(err, errFriendSelf):
			return nil, huma.Error400BadRequest("cannot friend self")
		case err != nil:
			return nil, serverError(ctx, "friend request: tx", err)
		}
		if status == "blocked" {
			return nil, huma.Error404NotFound("target not found")
		}
		d.Metrics.FriendRequest(observability.FriendRequestSent)
		return &friendStatusOutput{Body: friendStatusResult{Status: status}}, nil
	}
}

func friendAccept(d Deps) func(context.Context, *friendTargetInput) (*friendStatusOutput, error) {
	return func(ctx context.Context, in *friendTargetInput) (*friendStatusOutput, error) {
		return changeFriendStatus(ctx, d, in.PlayerID, "accepted")
	}
}

func friendReject(d Deps) func(context.Context, *friendTargetInput) (*friendStatusOutput, error) {
	return func(ctx context.Context, in *friendTargetInput) (*friendStatusOutput, error) {
		return changeFriendStatus(ctx, d, in.PlayerID, "rejected")
	}
}

func friendDelete(d Deps) func(context.Context, *friendTargetInput) (*struct{}, error) {
	return func(ctx context.Context, in *friendTargetInput) (*struct{}, error) {
		toUser := in.PlayerID
		fromUser, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}

		var affected int64
		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			fromAcc, err := callerAccount(ctx, tx, fromUser)
			if err != nil {
				return err
			}
			toAcc, err := targetAccount(ctx, tx, toUser)
			if err != nil {
				return err
			}
			n, qerr := q.DeleteFriendEdgeByAccount(ctx, sqlcgen.DeleteFriendEdgeByAccountParams{
				Me: fromAcc, Other: toAcc,
			})
			affected = n
			return qerr
		})
		switch {
		case errors.Is(err, errNoAccount):
			return nil, huma.Error403Forbidden(linkAccountMsg)
		case errors.Is(err, errTargetNoAccount), errors.Is(err, pgx.ErrNoRows):
			return nil, huma.Error404NotFound("not found")
		case err != nil:
			return nil, serverError(ctx, "friend delete: tx", err)
		}
		if affected == 0 {
			return nil, huma.Error404NotFound("not found")
		}
		return nil, nil
	}
}

func friendDeleteByAccount(d Deps) func(context.Context, *friendAccountInput) (*struct{}, error) {
	return func(ctx context.Context, in *friendAccountInput) (*struct{}, error) {
		err := removeEdgeByAccount(ctx, d, in.AccountID, func(q *sqlcgen.Queries, me, other pgtype.UUID) (int64, error) {
			return q.DeleteFriendEdgeByAccount(ctx, sqlcgen.DeleteFriendEdgeByAccountParams{Me: me, Other: other})
		})
		return nil, err
	}
}

func friendUnblockByAccount(d Deps) func(context.Context, *friendAccountInput) (*friendStatusOutput, error) {
	return func(ctx context.Context, in *friendAccountInput) (*friendStatusOutput, error) {
		err := removeEdgeByAccount(ctx, d, in.AccountID, func(q *sqlcgen.Queries, me, other pgtype.UUID) (int64, error) {
			return q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
				FromAccountID: me, ToAccountID: other, Status: "blocked",
			})
		})
		if err != nil {
			return nil, err
		}
		return &friendStatusOutput{Body: friendStatusResult{Status: "unblocked"}}, nil
	}
}

// removeEdgeByAccount runs remove for the caller and another account. With no
// edge to remove it answers 404, also when the account does not exist or has
// blocked the caller.
func removeEdgeByAccount(ctx context.Context, d Deps, accountID string, remove func(q *sqlcgen.Queries, me, other pgtype.UUID) (int64, error)) error {
	fromUser, ok := playerauth.IDFromContext(ctx)
	if !ok {
		return huma.Error401Unauthorized("no player")
	}
	other, err := uuid.Parse(accountID)
	if err != nil {
		return huma.Error404NotFound("not found")
	}

	var affected int64
	err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
		me, err := callerAccount(ctx, tx, fromUser)
		if err != nil {
			return err
		}
		affected, err = remove(sqlcgen.New(tx), me, pgtype.UUID{Bytes: other, Valid: true})
		return err
	})
	switch {
	case errors.Is(err, errNoAccount):
		return huma.Error403Forbidden(linkAccountMsg)
	case err != nil:
		return serverError(ctx, "friend edge by account: tx", err)
	case affected == 0:
		return huma.Error404NotFound("not found")
	}
	return nil
}

func friendBlock(d Deps) func(context.Context, *friendTargetInput) (*friendStatusOutput, error) {
	return func(ctx context.Context, in *friendTargetInput) (*friendStatusOutput, error) {
		return friendBlockToggle(ctx, d, in.PlayerID, true)
	}
}

func friendUnblock(d Deps) func(context.Context, *friendTargetInput) (*friendStatusOutput, error) {
	return func(ctx context.Context, in *friendTargetInput) (*friendStatusOutput, error) {
		return friendBlockToggle(ctx, d, in.PlayerID, false)
	}
}

func friendBlockToggle(ctx context.Context, d Deps, toUser int64, block bool) (*friendStatusOutput, error) {
	fromUser, ok := playerauth.IDFromContext(ctx)
	if !ok {
		return nil, huma.Error401Unauthorized("no player")
	}
	if fromUser == toUser {
		return nil, huma.Error400BadRequest("cannot block self")
	}

	err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		fromAcc, err := callerAccount(ctx, tx, fromUser)
		if err != nil {
			return err
		}
		toAcc, err := targetAccount(ctx, tx, toUser)
		if err != nil {
			return err
		}
		if fromAcc == toAcc {
			return errFriendSelf
		}
		if block {
			// Overwrite any prior edge; also clear the reverse edge so a
			// blocked pair shares no accepted/pending state.
			if _, derr := q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
				FromAccountID: toAcc, ToAccountID: fromAcc, Status: "accepted",
			}); derr != nil {
				return derr
			}
			_, _ = q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
				FromAccountID: toAcc, ToAccountID: fromAcc, Status: "pending",
			})
			return q.UpsertFriendEdgeStatusByAccount(ctx, sqlcgen.UpsertFriendEdgeStatusByAccountParams{
				FromAccountID: fromAcc, ToAccountID: toAcc, Status: "blocked",
			})
		}
		_, derr := q.DeleteFriendEdgeDirected(ctx, sqlcgen.DeleteFriendEdgeDirectedParams{
			FromAccountID: fromAcc, ToAccountID: toAcc, Status: "blocked",
		})
		return derr
	})
	switch {
	case errors.Is(err, errNoAccount):
		return nil, huma.Error403Forbidden(linkAccountMsg)
	// A nonexistent target id (ErrNoRows) must be indistinguishable from an
	// unlinked one.
	case errors.Is(err, errTargetNoAccount), errors.Is(err, pgx.ErrNoRows):
		return nil, huma.Error404NotFound("target not found")
	case errors.Is(err, errFriendSelf):
		return nil, huma.Error400BadRequest("cannot block self")
	case err != nil:
		return nil, serverError(ctx, "friend block: tx", err)
	}
	status := "blocked"
	if !block {
		status = "unblocked"
	}
	return &friendStatusOutput{Body: friendStatusResult{Status: status}}, nil
}

// changeFriendStatus is shared by accept/reject.
func changeFriendStatus(ctx context.Context, d Deps, other int64, newStatus string) (*friendStatusOutput, error) {
	// {player_id} is the OTHER user — for accept/reject the "from" of the
	// request is them, "to" is the current user.
	me, ok := playerauth.IDFromContext(ctx)
	if !ok {
		return nil, huma.Error401Unauthorized("no player")
	}

	err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		myAcc, err := callerAccount(ctx, tx, me)
		if err != nil {
			return err
		}
		otherAcc, err := targetAccount(ctx, tx, other)
		if err != nil {
			return err
		}
		n, err := q.ResolvePendingFriendEdge(ctx, sqlcgen.ResolvePendingFriendEdgeParams{
			FromAccountID: otherAcc, ToAccountID: myAcc, Status: newStatus,
		})
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		// Nothing moved: 404 when no edge exists, 409 when it is not pending.
		edge, err := q.GetFriendEdgeByAccount(ctx, sqlcgen.GetFriendEdgeByAccountParams{
			FromAccountID: otherAcc, ToAccountID: myAcc,
		})
		if err != nil {
			return err
		}
		if edge.Status == "blocked" {
			return errFriendBlocked
		}
		return errFriendIllegalTransition
	})
	switch {
	case errors.Is(err, errNoAccount):
		return nil, huma.Error403Forbidden(linkAccountMsg)
	// A block never reveals itself: the blockee gets the same 404 as with no edge.
	case errors.Is(err, errTargetNoAccount), errors.Is(err, pgx.ErrNoRows), errors.Is(err, errFriendBlocked):
		return nil, huma.Error404NotFound("no pending request")
	case errors.Is(err, errFriendIllegalTransition):
		return nil, huma.Error409Conflict("illegal transition")
	case err != nil:
		return nil, serverError(ctx, "friend status: tx", err)
	}
	switch newStatus {
	case "accepted":
		d.Metrics.FriendRequest(observability.FriendRequestAccepted)
	case "rejected":
		d.Metrics.FriendRequest(observability.FriendRequestDeclined)
	}
	return &friendStatusOutput{Body: friendStatusResult{Status: newStatus}}, nil
}

// allowedFriendStatuses guards the friends list.
var allowedFriendStatuses = map[string]struct{}{
	"pending":  {},
	"accepted": {},
	"rejected": {},
	"blocked":  {},
}

func friendsList(d Deps) func(context.Context, *friendsListInput) (*friendsListOutput, error) {
	return func(ctx context.Context, in *friendsListInput) (*friendsListOutput, error) {
		me, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		projectID, _ := playerauth.ProjectIDFromContext(ctx)
		status := in.Status
		if status == "" {
			status = "accepted"
		}
		if _, allowed := allowedFriendStatuses[status]; !allowed {
			return nil, huma.Error400BadRequest("invalid status")
		}
		limit := parseLimit(in.Limit, 50, 100)
		cursor := parseCursor(in.Cursor)

		var items []friendEntry
		var lastID int64
		err := d.ReadPool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			myAcc, err := callerAccount(ctx, tx, me)
			if err != nil {
				return err
			}
			rows, qerr := q.ListFriendsByStatusForAccount(ctx, sqlcgen.ListFriendsByStatusForAccountParams{
				Me: myAcc, Status: status, Cursor: cursor, RowLimit: limit,
			})
			if qerr != nil {
				return qerr
			}

			friendAccts := make([]pgtype.UUID, 0, len(rows))
			for _, row := range rows {
				other := row.ToAccountID
				if other == myAcc {
					other = row.FromAccountID
				}
				friendAccts = append(friendAccts, other)
			}

			idMap := map[pgtype.UUID]sqlcgen.ListAccountIdentitiesRow{}
			playerByAccount := map[pgtype.UUID]int64{}
			presMap := map[int64]sqlcgen.ListPresenceForUsersRow{}
			if len(friendAccts) > 0 {
				idRows, qerr := q.ListAccountIdentities(ctx, friendAccts)
				if qerr != nil {
					return qerr
				}
				for _, ir := range idRows {
					idMap[ir.ID] = ir
				}
				// Resolve each friend account to a player in the caller's
				// project for player_id + presence (best-effort). An account
				// with no player here also gets no email.
				if projectID > 0 {
					playerRows, qerr := q.ResolvePlayersForAccountsInProject(ctx, sqlcgen.ResolvePlayersForAccountsInProjectParams{
						ProjectID: projectID, AccountIds: friendAccts,
					})
					if qerr != nil {
						return qerr
					}
					playerIDs := make([]int64, 0, len(playerRows))
					for _, pr := range playerRows {
						playerByAccount[pr.PlayerAccountID] = pr.PlayerID
						playerIDs = append(playerIDs, pr.PlayerID)
					}
					// Presence (online status + current session) is shared only
					// between accepted friends. Never enrich a pending/blocked
					// list — otherwise sending a friend request would leak the
					// target's live presence without their consent.
					if status == "accepted" && len(playerIDs) > 0 {
						presRows, qerr := q.ListPresenceForUsers(ctx, playerIDs)
						if qerr != nil {
							return qerr
						}
						for _, pr := range presRows {
							presMap[pr.PlayerID] = pr
						}
					}
				}
			}

			for _, row := range rows {
				other := row.ToAccountID
				if other == myAcc {
					other = row.FromAccountID
				}
				entry := friendEntry{
					ID:        row.ID,
					AccountID: uuid.UUID(other.Bytes).String(),
					Status:    row.Status,
					CreatedAt: row.CreatedAt.Time.Format("2006-01-02T15:04:05Z07:00"),
					UpdatedAt: row.UpdatedAt.Time.Format("2006-01-02T15:04:05Z07:00"),
				}
				if ir, ok := idMap[other]; ok {
					// The email is only for an accepted friend that has a player
					// in this project. Anyone can send a request to any player
					// id, and a game must not read the address of a person who
					// never joined it.
					_, inProject := playerByAccount[other]
					if ir.Email != "" && status == "accepted" && inProject {
						email := ir.Email
						entry.Email = &email
					}
					entry.DisplayName = ir.DisplayName
				}
				if pid, ok := playerByAccount[other]; ok {
					id := pid
					entry.PlayerID = &id
					if pr, ok := presMap[pid]; ok {
						entry.Presence = &friendPresence{Status: pr.Status, SessionID: pr.SessionID}
					}
				}
				items = append(items, entry)
				lastID = row.ID
			}
			return nil
		})
		switch {
		case errors.Is(err, errNoAccount):
			return nil, huma.Error403Forbidden(linkAccountMsg)
		case err != nil:
			return nil, serverError(ctx, "friends list: tx", err)
		}
		if items == nil {
			items = []friendEntry{}
		}
		var next string
		if len(items) == int(limit) {
			next = strconv.FormatInt(lastID, 10)
		}
		return &friendsListOutput{Body: friendsListResult{Items: items, NextCursor: next}}, nil
	}
}
