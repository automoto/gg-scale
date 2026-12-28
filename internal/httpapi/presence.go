package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/realtime"
)

// Status length is enforced by the schema (huma counts runes, matching the DB
// CHECK char_length 1..32) → a missing/empty/oversize status is a 422.
// session_id is optional. It goes to each friend, so its length has a limit too.
type presenceUpdateRequest struct {
	Status    string  `json:"status" minLength:"1" maxLength:"32" example:"online"`
	SessionID *string `json:"session_id,omitempty" maxLength:"128" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
}

type presenceUpdateInput struct {
	Body presenceUpdateRequest
}

type presenceUpdateOutput struct {
	Body okResult
}

// okResult is the {"ok": true} acknowledgement body shared by fire-and-forget
// player endpoints.
type okResult struct {
	OK bool `json:"ok" example:"true"`
}

// registerPresence registers PUT /v1/presence.
func registerPresence(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID: "updatePresence",
		Method:      http.MethodPut,
		Path:        "/v1/presence",
		Summary:     "Update the caller's presence",
		Description: "Accepted friends see the status. When the last realtime connection of the player closes, " +
			"the player reads as offline a short time later. Set the presence again after a reconnect. " +
			"A player that never opens a realtime connection keeps the last status that it set.",
		Tags:     []string{"Friends & Presence"},
		Security: playerSecurity,
	}, func(ctx context.Context, in *presenceUpdateInput) (*presenceUpdateOutput, error) {
		callerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}

		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			return sqlcgen.New(tx).UpsertPresence(ctx, sqlcgen.UpsertPresenceParams{
				PlayerID:  callerID,
				Status:    in.Body.Status,
				SessionID: in.Body.SessionID,
			})
		})
		if err != nil {
			return nil, serverError(ctx, "presence update: tx", err)
		}

		// Best-effort WS fan-out to accepted friends' project_players in this
		// project. Friends are account-scoped; a block overwrites the
		// accepted edge, so blocked pairs are excluded here automatically.
		projectID, _ := playerauth.ProjectIDFromContext(ctx)
		pushPresence(ctx, d, callerID, projectID, in.Body.Status, in.Body.SessionID)

		out := &presenceUpdateOutput{}
		out.Body.OK = true
		return out, nil
	})
}

// pushPresence tells the friends of the player, best effort. ctx has the tenant.
func pushPresence(ctx context.Context, d Deps, playerID, projectID int64, status string, sessionID *string) {
	if d.Hub == nil {
		return
	}
	tenantID, _ := db.TenantFromContext(ctx)
	payload, _ := json.Marshal(map[string]any{
		"player_id":  playerID,
		"status":     status,
		"session_id": sessionID,
	})
	msg := realtime.Message{Type: "presence", Payload: json.RawMessage(payload)}
	_ = d.Hub.PushMany(ctx, tenantID, acceptedFriendPlayersInProject(ctx, d, playerID, projectID), msg)
}

// acceptedFriendPlayersInProject resolves the caller's account, lists their
// accepted friend accounts, and maps those accounts back to project_players in the
// given project. Best-effort: any error yields an empty slice (presence
// fan-out is not load-bearing). Anonymous callers have no account → no fan-out.
func acceptedFriendPlayersInProject(ctx context.Context, d Deps, callerID, projectID int64) []int64 {
	if projectID <= 0 {
		return nil
	}
	var out []int64
	if err := d.ReadPool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		myAcc, err := q.GetPlayerLinkedAccountID(ctx, callerID)
		if err != nil || !myAcc.Valid {
			return err
		}
		rows, err := q.ListFriendsByStatusForAccount(ctx, sqlcgen.ListFriendsByStatusForAccountParams{
			Me: myAcc, Status: "accepted", Cursor: 0, RowLimit: 1000,
		})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		friendAccts := make([]pgtype.UUID, 0, len(rows))
		for _, row := range rows {
			other := row.ToAccountID
			if other == myAcc {
				other = row.FromAccountID
			}
			friendAccts = append(friendAccts, other)
		}
		euRows, err := q.ResolvePlayersForAccountsInProject(ctx, sqlcgen.ResolvePlayersForAccountsInProjectParams{
			ProjectID: projectID, AccountIds: friendAccts,
		})
		if err != nil {
			return err
		}
		for _, er := range euRows {
			out = append(out, er.PlayerID)
		}
		return nil
	}); err != nil {
		slog.WarnContext(ctx, "presence fan-out: resolve friends", "err", err)
		return nil
	}
	return out
}
