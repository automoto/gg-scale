package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/gamesession"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/quota"
)

var (
	errGameSessionEnded     = errors.New("game session: ended")
	errGameSessionExpired   = errors.New("game session: expired")
	errGameSessionFull      = errors.New("game session: full")
	errGameSessionForbidden = errors.New("game session: caller not a member")
)

type gameSessionAddr struct {
	IP   string `json:"ip" maxLength:"255" example:"203.0.113.10"`
	Port int    `json:"port" example:"7777"`
}

func (a gameSessionAddr) valid() bool {
	return a.Port >= 1 && a.Port <= 65535
}

// Request fields are schema-optional so the handlers keep ownership of their
// (cross-field) validation → 400, matching the pre-migration wire.
type gameSessionCreateRequest struct {
	TitleID    string          `json:"title_id,omitempty" maxLength:"128" example:"my-game"`
	PublicAddr gameSessionAddr `json:"public_addr,omitempty"`
	Props      json.RawMessage `json:"props,omitempty" doc:"The server refuses props over its size limit (default 16384 bytes) with 422." example:"{\"map\":\"arena-2\"}"`
	MaxPlayers int             `json:"max_players,omitempty" example:"8"`
	Private    bool            `json:"private,omitempty" example:"false"`
}

type gameSessionJoinRequest struct {
	PublicAddr gameSessionAddr `json:"public_addr,omitempty"`
}

type gameSessionHeartbeatRequest struct {
	QoS *json.RawMessage `json:"qos,omitempty" doc:"The server refuses a qos over its size limit (default 4096 bytes) with 422." example:"{\"rtt_ms\":48}"`
}

type peerEntry struct {
	PlayerID    int64           `json:"player_id" example:"87"`
	XUID        string          `json:"xuid,omitempty" example:"2533274790395904"`
	DisplayName string          `json:"display_name,omitempty" example:"Nova Fox"`
	Addr        gameSessionAddr `json:"addr"`
}

type gameSessionResponse struct {
	SessionID string      `json:"session_id" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
	JoinCode  string      `json:"join_code" example:"XKCD42"`
	State     string      `json:"state" example:"open"`
	ExpiresAt time.Time   `json:"expires_at" example:"2026-01-02T15:04:05Z"`
	Peers     []peerEntry `json:"peers"`
}

func buildPeerEntries(rows []sqlcgen.ListGameSessionPeersRow) []peerEntry {
	out := make([]peerEntry, 0, len(rows))
	for _, r := range rows {
		p := peerEntry{PlayerID: r.PlayerID}
		if r.Xuid != nil {
			p.XUID = *r.Xuid
		}
		if r.DisplayName != nil {
			p.DisplayName = *r.DisplayName
		}
		if r.Ip != nil {
			p.Addr.IP = *r.Ip
		}
		if r.Port != nil {
			p.Addr.Port = int(*r.Port)
		}
		out = append(out, p)
	}
	return out
}

type gameSessionOutput struct {
	Body gameSessionResponse
}

type gameSessionCreateInput struct {
	Body gameSessionCreateRequest
}

type gameSessionIDInput struct {
	ID string `path:"id" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
}

type gameSessionJoinInput struct {
	ID   string `path:"id" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
	Body gameSessionJoinRequest
}

type gameSessionHeartbeatInput struct {
	ID   string `path:"id" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
	Body gameSessionHeartbeatRequest
}

type gameSessionResolveInput struct {
	JoinCode string `query:"joinCode" example:"XKCD42"`
}

// gameSessionListMaxLimit caps a session-browser page, matching the friends
// and storage list endpoints.
const gameSessionListMaxLimit = 100

type gameSessionListInput struct {
	TitleID string `query:"title_id" example:"my-game"`
	Limit   string `query:"limit" example:"50"`
	Cursor  string `query:"cursor" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
}

// publicGameSessionEntry is a browsable session as any player in the project
// may see it: public fields only — no join code and no peer addresses.
type publicGameSessionEntry struct {
	SessionID       string          `json:"session_id" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
	TitleID         string          `json:"title_id,omitempty" example:"my-game"`
	Props           json.RawMessage `json:"props" example:"{\"map\":\"arena-2\"}"`
	PlayerCount     int             `json:"player_count" example:"3"`
	MaxPlayers      int             `json:"max_players" example:"8"`
	HostPlayerID    int64           `json:"host_player_id" example:"87"`
	HostDisplayName string          `json:"host_display_name,omitempty" example:"Nova Fox"`
	CreatedAt       time.Time       `json:"created_at" example:"2026-01-02T15:04:05Z"`
}

type gameSessionListResult struct {
	Items      []publicGameSessionEntry `json:"items"`
	NextCursor string                   `json:"next_cursor" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
}

type gameSessionListOutput struct {
	Body gameSessionListResult
}

type gameSessionResolveResult struct {
	SessionID string `json:"session_id" example:"gs_9f86d081884c7d659a2feaa0c55ad015"`
}

type gameSessionResolveOutput struct {
	Body gameSessionResolveResult
}

type gameSessionHeartbeatResult struct {
	OK    bool        `json:"ok"`
	Peers []peerEntry `json:"peers"`
}

type gameSessionHeartbeatOutput struct {
	Body gameSessionHeartbeatResult
}

func registerGameSessionRoutes(api huma.API, d Deps) {
	registerGameSessionSignalRoutes(api, d)
	huma.Register(api, huma.Operation{
		OperationID: "createGameSession",
		Method:      http.MethodPost,
		Path:        "/v1/game-session",
		Summary:     "Create a game session",
		Description: "Creates a session with a one-hour lifetime window. Member " +
			"heartbeats slide the window forward, so an active session stays " +
			"alive for the length of the match while an idle one expires within " +
			"the hour. When the match ends, the host should DELETE the session " +
			"— that frees the project's open-session slot immediately instead " +
			"of waiting for expiry.",
		Tags:          []string{"Game Sessions & Invites"},
		Security:      playerSecurity,
		DefaultStatus: http.StatusCreated,
	}, gameSessionCreate(d))

	huma.Register(api, huma.Operation{
		OperationID: "resolveGameSession",
		Method:      http.MethodGet,
		Path:        "/v1/game-session",
		Summary:     "Resolve a game session by join code",
		Tags:        []string{"Game Sessions & Invites"},
		Security:    playerSecurity,
	}, gameSessionResolve(d))

	huma.Register(api, huma.Operation{
		OperationID: "listGameSessions",
		Method:      http.MethodGet,
		Path:        "/v1/game-sessions",
		Summary:     "Browse public game sessions",
		Description: "The server browser: lists open, public, non-full sessions in the " +
			"caller's project. Player counts and liveness come from member " +
			"heartbeats — a session with no heartbeat in the last 30 seconds is " +
			"not listed. Filter by title_id; page with limit and cursor " +
			"(next_cursor from the previous page). Join a listed session with " +
			"POST /v1/game-session/{id}/join. Complements the matchmaker and " +
			"join codes; private sessions are never listed.",
		Tags:     []string{"Game Sessions & Invites"},
		Security: playerSecurity,
	}, gameSessionList(d))

	huma.Register(api, huma.Operation{
		OperationID: "getGameSession",
		Method:      http.MethodGet,
		Path:        "/v1/game-session/{id}",
		Summary:     "Get a game session",
		Tags:        []string{"Game Sessions & Invites"},
		Security:    playerSecurity,
	}, gameSessionGet(d))

	huma.Register(api, huma.Operation{
		OperationID: "joinGameSession",
		Method:      http.MethodPost,
		Path:        "/v1/game-session/{id}/join",
		Summary:     "Join a game session",
		Tags:        []string{"Game Sessions & Invites"},
		Security:    playerSecurity,
	}, gameSessionJoin(d))

	huma.Register(api, huma.Operation{
		OperationID: "heartbeatGameSession",
		Method:      http.MethodPost,
		Path:        "/v1/game-session/{id}/heartbeat",
		Summary:     "Heartbeat a game session peer",
		Description: "Marks the caller's peer as alive and returns the current " +
			"roster. A member heartbeat also extends the session's expiry when " +
			"under 30 minutes remain, keeping active matches alive past the " +
			"one-hour default window. A member that sent no heartbeat for more " +
			"than 30 seconds loses its place when another player takes it: the " +
			"answer is then 409.",
		Tags:     []string{"Game Sessions & Invites"},
		Security: playerSecurity,
	}, gameSessionHeartbeat(d))

	huma.Register(api, huma.Operation{
		OperationID: "leaveGameSession",
		Method:      http.MethodDelete,
		Path:        "/v1/game-session/{id}",
		Summary:     "Leave (or, for the host, end) a game session",
		Description: "A joiner is removed from the roster; the host ends the " +
			"session for everyone. Call this from the host when the match ends " +
			"— an ended session stops counting against the project's " +
			"open-session limit immediately.",
		Tags:          []string{"Game Sessions & Invites"},
		Security:      playerSecurity,
		DefaultStatus: http.StatusNoContent,
	}, gameSessionLeave(d))
}

func gameSessionCreate(d Deps) func(context.Context, *gameSessionCreateInput) (*gameSessionOutput, error) {
	return func(ctx context.Context, in *gameSessionCreateInput) (*gameSessionOutput, error) {
		req := in.Body
		projectID, ok := db.ProjectFromContext(ctx)
		if !ok {
			return nil, huma.Error400BadRequest("api key has no project pin")
		}
		hostUserID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		if !req.PublicAddr.valid() {
			return nil, huma.Error400BadRequest("public_addr.port out of range")
		}
		// max_players is omitempty: 0 means "unset" and the service applies the
		// default. A negative value is never valid, so reject it rather than
		// silently coercing it to the default.
		if req.MaxPlayers < 0 {
			return nil, huma.Error400BadRequest("max_players must not be negative")
		}
		if req.MaxPlayers > gamesession.MaxPlayersLimit {
			return nil, huma.Error400BadRequest("max_players exceeds limit")
		}
		if d.GameSessions == nil {
			return nil, huma.Error503ServiceUnavailable("game sessions unavailable")
		}

		created, err := d.GameSessions.Create(ctx, gamesession.CreateParams{
			ProjectID:    projectID,
			HostPlayerID: hostUserID,
			TitleID:      req.TitleID,
			Props:        req.Props,
			MaxPlayers:   req.MaxPlayers,
			Private:      req.Private,
			Members: []gamesession.Member{{
				PlayerID: hostUserID,
				Addr: &gamesession.Addr{
					IP:   req.PublicAddr.IP,
					Port: int32(req.PublicAddr.Port), //nolint:gosec // validated: 1–65535
				},
			}},
		})
		var tooLarge *gamesession.TooLargeError
		switch {
		case errors.As(err, &tooLarge):
			return nil, huma.Error422UnprocessableEntity(tooLarge.Error())
		case errors.Is(err, gamesession.ErrProjectCapped):
			var qe *quota.ErrQuotaExceeded
			if errors.As(err, &qe) {
				d.Metrics.QuotaRejection(qe.Axis)
			}
			return nil, huma.Error429TooManyRequests("session limit reached for this project")
		case errors.Is(err, gamesession.ErrHostCapped):
			return nil, huma.Error429TooManyRequests("session limit reached for this player: end an open session first")
		case err != nil:
			return nil, serverError(ctx, "game session create", err)
		}

		return &gameSessionOutput{Body: gameSessionResponse{
			SessionID: created.SessionID,
			JoinCode:  created.JoinCode,
			State:     created.State,
			ExpiresAt: created.ExpiresAt,
			Peers:     buildPeerEntries(created.Peers),
		}}, nil
	}
}

// canAccessPrivateSession reports whether callerID may see or join a private
// session: the host, an existing peer, or the holder of an unexpired invite.
func canAccessPrivateSession(ctx context.Context, q *sqlcgen.Queries, sessionID string, hostPlayerID, callerID int64) (bool, error) {
	if callerID == hostPlayerID {
		return true, nil
	}
	member, err := q.IsGameSessionMember(ctx, sqlcgen.IsGameSessionMemberParams{
		SessionID: sessionID, PlayerID: callerID,
	})
	if err != nil {
		return false, err
	}
	if member {
		return true, nil
	}
	invites, err := q.CountPendingGameInviteForSessionPlayer(ctx, sqlcgen.CountPendingGameInviteForSessionPlayerParams{
		SessionID: sessionID, ToPlayerID: callerID,
	})
	if err != nil {
		return false, err
	}
	return invites > 0, nil
}

func gameSessionGet(d Deps) func(context.Context, *gameSessionIDInput) (*gameSessionOutput, error) {
	return func(ctx context.Context, in *gameSessionIDInput) (*gameSessionOutput, error) {
		sessionID := in.ID
		callerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		projectID, ok := db.ProjectFromContext(ctx)
		if !ok {
			return nil, huma.Error400BadRequest("api key has no project pin")
		}

		var (
			sess  sqlcgen.GetGameSessionRow
			peers []sqlcgen.ListGameSessionPeersRow
		)
		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			var qerr error
			sess, qerr = q.GetGameSession(ctx, sqlcgen.GetGameSessionParams{ProjectID: projectID, ID: sessionID})
			if qerr != nil {
				return qerr
			}
			// The roster (peer public IP:port) is member-only — the host or an
			// existing peer. A non-member gets 404 so neither the roster nor
			// the session's existence leaks (mirrors the heartbeat handler).
			member, qerr := canAccessPrivateSession(ctx, q, sessionID, sess.HostPlayerID, callerID)
			if qerr != nil {
				return qerr
			}
			if !member {
				return errGameSessionForbidden
			}
			peers, qerr = q.ListGameSessionPeers(ctx, sqlcgen.ListGameSessionPeersParams{SessionID: sessionID, ViewerID: callerID})
			return qerr
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errGameSessionForbidden) {
				return nil, huma.Error404NotFound("not found")
			}
			return nil, serverError(ctx, "game session get: tx", err)
		}

		return &gameSessionOutput{Body: gameSessionResponse{
			SessionID: sess.ID,
			JoinCode:  sess.JoinCode,
			State:     gamesession.EffectiveState(sess.State, sess.ExpiresAt.Time),
			ExpiresAt: sess.ExpiresAt.Time,
			Peers:     buildPeerEntries(peers),
		}}, nil
	}
}

func gameSessionResolve(d Deps) func(context.Context, *gameSessionResolveInput) (*gameSessionResolveOutput, error) {
	return func(ctx context.Context, in *gameSessionResolveInput) (*gameSessionResolveOutput, error) {
		joinCode := in.JoinCode
		if joinCode == "" {
			return nil, huma.Error400BadRequest("joinCode required")
		}
		callerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		projectID, ok := db.ProjectFromContext(ctx)
		if !ok {
			return nil, huma.Error400BadRequest("api key has no project pin")
		}

		var row sqlcgen.GetGameSessionByJoinCodeRow
		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			var qerr error
			row, qerr = q.GetGameSessionByJoinCode(ctx, sqlcgen.GetGameSessionByJoinCodeParams{ProjectID: projectID, JoinCode: joinCode})
			if qerr != nil {
				return qerr
			}
			// A private session is not discoverable by join code alone: only
			// the host, an existing member, or an invitee may resolve it.
			if row.Private {
				allowed, aerr := canAccessPrivateSession(ctx, q, row.ID, row.HostPlayerID, callerID)
				if aerr != nil {
					return aerr
				}
				if !allowed {
					return errGameSessionForbidden
				}
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errGameSessionForbidden) {
				return nil, huma.Error404NotFound("not found")
			}
			return nil, serverError(ctx, "game session resolve: tx", err)
		}

		return &gameSessionResolveOutput{Body: gameSessionResolveResult{SessionID: row.ID}}, nil
	}
}

func gameSessionList(d Deps) func(context.Context, *gameSessionListInput) (*gameSessionListOutput, error) {
	return func(ctx context.Context, in *gameSessionListInput) (*gameSessionListOutput, error) {
		if _, ok := playerauth.IDFromContext(ctx); !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		projectID, ok := db.ProjectFromContext(ctx)
		if !ok {
			return nil, huma.Error400BadRequest("api key has no project pin")
		}
		limit := parseLimit(in.Limit, 50, gameSessionListMaxLimit)

		// Fetch one extra row: only a real next page sets the cursor, so a
		// client looping until next_cursor clears never makes a wasted
		// empty-page request.
		var rows []sqlcgen.ListPublicOpenGameSessionsRow
		err := d.ReadPool.Q(ctx, func(tx pgx.Tx) error {
			var qerr error
			rows, qerr = sqlcgen.New(tx).ListPublicOpenGameSessions(ctx, sqlcgen.ListPublicOpenGameSessionsParams{
				ProjectID: projectID, CursorID: in.Cursor, TitleID: in.TitleID, RowLimit: limit + 1,
			})
			return qerr
		})
		if err != nil {
			return nil, serverError(ctx, "game session list: tx", err)
		}
		hasMore := len(rows) > int(limit)
		if hasMore {
			rows = rows[:limit]
		}

		items := make([]publicGameSessionEntry, 0, len(rows))
		for _, r := range rows {
			e := publicGameSessionEntry{
				SessionID:    r.ID,
				TitleID:      r.TitleID,
				Props:        json.RawMessage(r.Props),
				PlayerCount:  int(r.PlayerCount),
				MaxPlayers:   int(r.MaxPlayers),
				HostPlayerID: r.HostPlayerID,
				CreatedAt:    r.CreatedAt.Time,
			}
			if r.HostDisplayName != nil {
				e.HostDisplayName = *r.HostDisplayName
			}
			items = append(items, e)
		}
		var next string
		if hasMore {
			next = rows[len(rows)-1].ID
		}
		return &gameSessionListOutput{Body: gameSessionListResult{Items: items, NextCursor: next}}, nil
	}
}

func gameSessionJoin(d Deps) func(context.Context, *gameSessionJoinInput) (*gameSessionOutput, error) {
	return func(ctx context.Context, in *gameSessionJoinInput) (*gameSessionOutput, error) {
		req := in.Body
		sessionID := in.ID
		joinerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		projectID, ok := db.ProjectFromContext(ctx)
		if !ok {
			return nil, huma.Error400BadRequest("api key has no project pin")
		}
		if !req.PublicAddr.valid() {
			return nil, huma.Error400BadRequest("public_addr.port out of range")
		}

		ip := req.PublicAddr.IP
		port := int32(req.PublicAddr.Port) //nolint:gosec // validated: 1–65535

		var (
			sess  sqlcgen.GetGameSessionForUpdateRow
			peers []sqlcgen.ListGameSessionPeersRow
		)
		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			var qerr error
			// FOR UPDATE serializes concurrent joins for this session so the
			// capacity check below can't be raced.
			sess, qerr = q.GetGameSessionForUpdate(ctx, sqlcgen.GetGameSessionForUpdateParams{ProjectID: projectID, ID: sessionID})
			if qerr != nil {
				return qerr
			}
			// A private session admits only the host, an existing member, or an
			// invitee — even a caller who somehow learned the session id.
			if sess.Private {
				allowed, aerr := canAccessPrivateSession(ctx, q, sessionID, sess.HostPlayerID, joinerID)
				if aerr != nil {
					return aerr
				}
				if !allowed {
					return errGameSessionForbidden
				}
			}
			if sess.State == "ended" {
				return errGameSessionEnded
			}
			if sess.ExpiresAt.Time.Before(time.Now()) {
				return errGameSessionExpired
			}
			active, qerr := q.CountActiveGameSessionPeers(ctx, sqlcgen.CountActiveGameSessionPeersParams{
				SessionID:     sessionID,
				ExcludeUserID: joinerID,
			})
			if qerr != nil {
				return qerr
			}
			if active >= int64(sess.MaxPlayers) {
				return errGameSessionFull
			}
			if qerr := q.UpsertGameSessionPeer(ctx, sqlcgen.UpsertGameSessionPeerParams{
				SessionID: sessionID,
				PlayerID:  joinerID,
				Ip:        &ip,
				Port:      &port,
				Qos:       []byte("{}"),
			}); qerr != nil {
				return qerr
			}
			// A matchmade session starts on the short pending TTL; the first
			// join proves the match is live, so promote it to a full lifetime.
			if gamesession.IsMatchmade(sess.Props) {
				promoted := pgtype.Timestamptz{Time: time.Now().Add(gamesession.DefaultTTL), Valid: true}
				if qerr := q.ExtendGameSessionExpiry(ctx, sqlcgen.ExtendGameSessionExpiryParams{
					ExpiresAt: promoted,
					ProjectID: projectID,
					ID:        sessionID,
				}); qerr != nil {
					return qerr
				}
				if promoted.Time.After(sess.ExpiresAt.Time) {
					sess.ExpiresAt = promoted
				}
			}
			peers, qerr = q.ListGameSessionPeers(ctx, sqlcgen.ListGameSessionPeersParams{SessionID: sessionID, ViewerID: joinerID})
			return qerr
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errGameSessionForbidden):
			return nil, huma.Error404NotFound("not found")
		case errors.Is(err, errGameSessionEnded), errors.Is(err, errGameSessionExpired):
			return nil, huma.Error410Gone("session no longer joinable")
		case errors.Is(err, errGameSessionFull):
			return nil, huma.Error409Conflict("session is full")
		case err != nil:
			return nil, serverError(ctx, "game session join: tx", err)
		}

		return &gameSessionOutput{Body: gameSessionResponse{
			SessionID: sess.ID,
			JoinCode:  sess.JoinCode,
			State:     sess.State,
			ExpiresAt: sess.ExpiresAt.Time,
			Peers:     buildPeerEntries(peers),
		}}, nil
	}
}

func gameSessionHeartbeat(d Deps) func(context.Context, *gameSessionHeartbeatInput) (*gameSessionHeartbeatOutput, error) {
	return func(ctx context.Context, in *gameSessionHeartbeatInput) (*gameSessionHeartbeatOutput, error) {
		req := in.Body
		sessionID := in.ID
		callerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}

		// nil qos preserves the stored value (see TouchGameSessionPeer).
		var qos []byte
		if req.QoS != nil {
			qos = []byte(*req.QoS)
		}
		if d.GameSessions == nil {
			return nil, huma.Error503ServiceUnavailable("game sessions unavailable")
		}
		if err := d.GameSessions.CheckQoS(qos); err != nil {
			return nil, huma.Error422UnprocessableEntity(err.Error())
		}

		var (
			peers    []sqlcgen.ListGameSessionPeersRow
			isMember bool
		)
		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			maxPlayers, qerr := q.LockGameSessionForHeartbeat(ctx, sessionID)
			if errors.Is(qerr, pgx.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			wasSilent, qerr := q.TouchGameSessionPeer(ctx, sqlcgen.TouchGameSessionPeerParams{
				Qos:       qos,
				SessionID: sessionID,
				PlayerID:  callerID,
			})
			// No row touched → the caller isn't a member of this session.
			// Stop before listing peers so a non-member can't poll the roster.
			if errors.Is(qerr, pgx.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			isMember = true
			// A member that was silent past the activity window gave up its
			// place, and a join can have taken it.
			active, qerr := q.CountActiveGameSessionPeers(ctx, sqlcgen.CountActiveGameSessionPeersParams{
				SessionID:     sessionID,
				ExcludeUserID: callerID,
			})
			if qerr != nil {
				return qerr
			}
			if wasSilent && active >= int64(maxPlayers) {
				return errGameSessionFull
			}
			// Sliding lifetime: extend only when the session is close to
			// expiring (the query self-gates on the threshold, so steady
			// heartbeats don't rewrite the row).
			now := time.Now()
			if _, qerr := q.ExtendGameSessionExpiryOnHeartbeat(ctx, sqlcgen.ExtendGameSessionExpiryOnHeartbeatParams{
				ExpiresAt: pgtype.Timestamptz{Time: now.Add(gamesession.DefaultTTL), Valid: true},
				ID:        sessionID,
				Threshold: pgtype.Timestamptz{Time: now.Add(gamesession.HeartbeatExtendThreshold), Valid: true},
			}); qerr != nil {
				return qerr
			}
			peers, qerr = q.ListGameSessionPeers(ctx, sqlcgen.ListGameSessionPeersParams{SessionID: sessionID, ViewerID: callerID})
			return qerr
		})
		if errors.Is(err, errGameSessionFull) {
			return nil, huma.Error409Conflict("session is full")
		}
		if err != nil {
			return nil, serverError(ctx, "game session heartbeat: tx", err)
		}
		if !isMember {
			return nil, huma.Error404NotFound("not a member of this session")
		}

		return &gameSessionHeartbeatOutput{Body: gameSessionHeartbeatResult{OK: true, Peers: buildPeerEntries(peers)}}, nil
	}
}

func gameSessionLeave(d Deps) func(context.Context, *gameSessionIDInput) (*struct{}, error) {
	return func(ctx context.Context, in *gameSessionIDInput) (*struct{}, error) {
		sessionID := in.ID
		callerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		projectID, ok := db.ProjectFromContext(ctx)
		if !ok {
			return nil, huma.Error400BadRequest("api key has no project pin")
		}

		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			sess, qerr := q.GetGameSession(ctx, sqlcgen.GetGameSessionParams{ProjectID: projectID, ID: sessionID})
			if qerr != nil {
				return qerr
			}
			if sess.HostPlayerID == callerID {
				// Host leaving → end the session and clear its roster so peer
				// rows don't linger until GC.
				if qerr := q.UpdateGameSessionState(ctx, sqlcgen.UpdateGameSessionStateParams{
					State:     "ended",
					ProjectID: projectID,
					ID:        sessionID,
				}); qerr != nil {
					return qerr
				}
				return q.DeleteAllGameSessionPeers(ctx, sessionID)
			}
			// Joiner leaving → remove only their peer row.
			return q.DeleteGameSessionPeer(ctx, sqlcgen.DeleteGameSessionPeerParams{
				SessionID: sessionID,
				PlayerID:  callerID,
			})
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, huma.Error404NotFound("not found")
			}
			return nil, serverError(ctx, "game session leave: tx", err)
		}

		return nil, nil
	}
}
