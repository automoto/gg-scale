-- name: CreateGameSession :one
INSERT INTO game_session (id, join_code, tenant_id, project_id, title_id, host_player_id, props, max_players, private, expires_at)
VALUES (
    sqlc.arg('id'),
    sqlc.arg('join_code'),
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg('project_id'),
    sqlc.arg('title_id'),
    sqlc.arg('host_player_id'),
    sqlc.arg('props'),
    sqlc.arg('max_players'),
    sqlc.arg('private'),
    sqlc.arg('expires_at')
)
RETURNING id, join_code, state, created_at;

-- name: GetGameSession :one
-- Scoped by project as well as tenant: the caller's key is project-pinned, so a
-- player in project A must not read a session belonging to project B of the same
-- tenant (which would leak peers' public IP:port across projects).
SELECT id, join_code, project_id, title_id, host_player_id, state, props, max_players, private, created_at, expires_at
FROM game_session
WHERE tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg('project_id')
  AND id = sqlc.arg('id');

-- name: GetGameSessionForUpdate :one
-- Row-locking variant used by the join handler so concurrent joins for the
-- same session serialize on the session row and max_players is enforced
-- without a TOCTOU race. Project-scoped (see GetGameSession).
SELECT id, join_code, project_id, title_id, host_player_id, state, props, max_players, private, created_at, expires_at
FROM game_session
WHERE tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg('project_id')
  AND id = sqlc.arg('id')
FOR UPDATE;

-- name: LockGameSessionForHeartbeat :one
-- Each heartbeat locks the session first, like the join, so its capacity check
-- cannot race a join or another heartbeat. NO KEY UPDATE conflicts with the join's FOR UPDATE
-- but not with the foreign-key lock of a signal insert.
SELECT max_players
FROM game_session
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg('id')
FOR NO KEY UPDATE;

-- name: GetGameSessionByJoinCode :one
-- Open, unexpired sessions only — an expired session lingering before GC
-- must not be resolvable by join code. Returns private + host so the handler
-- can withhold a private session from a non-member/non-invitee. Project-scoped
-- so a join code can't resolve a session in another project of the same tenant.
SELECT id, join_code, state, private, host_player_id
FROM game_session
WHERE tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg('project_id')
  AND join_code = sqlc.arg('join_code')
  AND state     = 'open'
  AND expires_at > now();

-- name: UpdateGameSessionState :exec
UPDATE game_session
SET state = sqlc.arg('state')
WHERE tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg('project_id')
  AND id = sqlc.arg('id');

-- name: LockProjectForGameSessionCreate :exec
-- Transaction-scoped advisory lock serializing session creation per project
-- so the open-session cap can't be raced past. Released on commit/rollback.
SELECT pg_advisory_xact_lock(hashtextextended('game_session_cap', sqlc.arg('project_id')));

-- name: CountOpenGameSessionsForProject :one
-- Counts non-ended, non-expired sessions for the project. Used in the
-- create handler to enforce a per-project session cap.
SELECT count(*) FROM game_session
WHERE project_id = sqlc.arg('project_id')
  AND tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND state     != 'ended'
  AND expires_at > now();

-- name: CountOpenGameSessionsCreatedByHost :one
-- Counts the live sessions that this player created. A session of the
-- matchmaker has the flag; the server removes it from the props of a player.
SELECT count(*) FROM game_session
WHERE project_id = sqlc.arg('project_id')
  AND tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND state     != 'ended'
  AND expires_at > now()
  AND host_player_id = sqlc.arg('host_player_id')
  AND NOT props @> '{"matchmade": true}';

-- name: EndSilentGameSessionOfHost :execrows
-- Ends the oldest live session of this player that no peer answers in, for
-- example after a crash of the game. A locked row is in use, so it is skipped.
UPDATE game_session
SET state = 'ended'
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = (
    SELECT s.id FROM game_session s
    WHERE s.project_id = sqlc.arg('project_id')
      AND s.tenant_id  = current_setting('app.tenant_id', true)::bigint
      AND s.state     != 'ended'
      AND s.expires_at > now()
      AND s.created_at < now() - interval '2 minutes'
      AND s.host_player_id = sqlc.arg('host_player_id')
      AND NOT s.props @> '{"matchmade": true}'
      AND NOT EXISTS (
          SELECT 1 FROM game_session_peer p
          WHERE p.session_id = s.id AND p.last_seen > now() - interval '2 minutes')
    ORDER BY s.created_at
    LIMIT 1
    FOR UPDATE SKIP LOCKED);

-- name: ExtendGameSessionExpiry :exec
-- Pushes a session's expiry out to the given time when that is later. The
-- join handler uses it to promote a short-lived pending matchmade session
-- to its full lifetime once a player actually joins.
UPDATE game_session
SET expires_at = greatest(expires_at, sqlc.arg('expires_at'))
WHERE tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg('project_id')
  AND id = sqlc.arg('id');

-- name: ExtendGameSessionExpiryOnHeartbeat :execrows
-- Sliding-window extension for member heartbeats: push the expiry out only
-- when less than the threshold remains, so steady heartbeats don't rewrite
-- the row every few seconds (self-gating, single statement — deliberately
-- NOT the greatest-wins ExtendGameSessionExpiry, which writes on every
-- call). Never revives an ended or already-expired session.
UPDATE game_session
SET expires_at = sqlc.arg('expires_at')
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg('id')
  AND state != 'ended'
  AND expires_at > now()
  AND expires_at < sqlc.arg('threshold');

-- name: ListPublicOpenGameSessions :many
-- The public session browser: open, public, unexpired sessions in the
-- caller's project that still have room. Player counts come from the peer
-- heartbeat window (last_seen within 30 s, matching ListGameSessionPeers), and
-- a session with no live peer is a ghost lobby nobody can play in, so it is
-- excluded too. Keyset-paginated on the session id.
SELECT
    s.id,
    s.title_id,
    s.props,
    s.max_players,
    s.host_player_id,
    s.created_at,
    a.display_name AS host_display_name,
    count(p.player_id) AS player_count
FROM game_session s
LEFT JOIN game_session_peer p
    ON p.session_id = s.id AND p.last_seen > now() - interval '30 seconds'
LEFT JOIN project_players pp ON pp.id = s.host_player_id AND pp.deleted_at IS NULL
LEFT JOIN player_accounts a ON a.id = pp.player_account_id
WHERE s.tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND s.project_id = sqlc.arg('project_id')
  AND s.private    = false
  AND s.state      = 'open'
  AND s.expires_at > now()
  AND s.id > sqlc.arg('cursor_id')
  AND (sqlc.arg('title_id')::text = '' OR s.title_id = sqlc.arg('title_id'))
GROUP BY s.id, a.display_name
HAVING count(p.player_id) > 0
   AND count(p.player_id) < s.max_players
ORDER BY s.id
LIMIT sqlc.arg('row_limit');

-- name: DeleteExpiredGameSessionsForTenant :execrows
-- Removes sessions past their expiry for the current tenant. Called once
-- per tenant by the GC goroutine.
DELETE FROM game_session
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND expires_at < now();
