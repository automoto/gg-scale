-- A silent peer keeps its row until it leaves or the session ends: in a private
-- session the row is also the right to come back. Every query that counts or
-- lists active peers filters on last_seen.

-- name: UpsertGameSessionPeer :exec
INSERT INTO game_session_peer (tenant_id, session_id, player_id, ip, port, qos, last_seen)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg('session_id'),
    sqlc.arg('player_id'),
    sqlc.arg('ip'),
    sqlc.arg('port'),
    sqlc.arg('qos'),
    now()
)
ON CONFLICT (session_id, player_id)
DO UPDATE SET
    ip        = EXCLUDED.ip,
    port      = EXCLUDED.port,
    qos       = EXCLUDED.qos,
    last_seen = now();

-- name: TouchGameSessionPeer :one
-- Returns no row when the caller isn't a member of the session, so the
-- heartbeat handler can reject non-members instead of leaking the roster.
-- was_silent tells that the caller gave up its place before this heartbeat. It
-- uses clock_timestamp(): now() is the start of the transaction, which can be
-- before a join that got the session lock first and took the place.
UPDATE game_session_peer AS p
SET last_seen = now(),
    qos       = CASE WHEN sqlc.arg('qos')::jsonb IS NOT NULL THEN sqlc.arg('qos') ELSE p.qos END
FROM game_session_peer AS old
WHERE p.session_id = sqlc.arg('session_id')
  AND p.player_id  = sqlc.arg('player_id')
  AND old.session_id = p.session_id
  AND old.player_id  = p.player_id
RETURNING (old.last_seen <= clock_timestamp() - interval '30 seconds')::boolean AS was_silent;

-- name: ListGameSessionPeers :many
-- Returns active peers (last_seen within 30 s) with each peer's optional
-- xuid and display name (from the linked global account, when present).
-- RLS on game_session_peer scopes rows to the current tenant. The list shows
-- network addresses, so it leaves out a peer when it or the viewer blocked the
-- other.
SELECT
    p.player_id,
    p.ip,
    p.port,
    p.qos,
    p.last_seen,
    u.xuid,
    a.display_name
FROM game_session_peer p
LEFT JOIN project_players u ON u.id = p.player_id
LEFT JOIN player_accounts a ON a.id = u.player_account_id
WHERE p.session_id = sqlc.arg('session_id')
  AND p.last_seen  > now() - interval '30 seconds'
  AND NOT EXISTS (
      SELECT 1
      FROM project_players v
      JOIN friend_edges f ON f.status = 'blocked'
       AND ((f.from_account_id = v.player_account_id AND f.to_account_id = u.player_account_id)
         OR (f.from_account_id = u.player_account_id AND f.to_account_id = v.player_account_id))
      WHERE v.id = sqlc.arg('viewer_id'))
ORDER BY p.last_seen ASC;

-- name: IsGameSessionMember :one
SELECT EXISTS (
    SELECT 1 FROM game_session_peer
    WHERE session_id  = sqlc.arg('session_id')
      AND player_id = sqlc.arg('player_id')
) AS is_member;

-- name: CountActiveGameSessionPeers :one
-- Counts peers seen within the activity window, excluding a given user so a
-- re-joining member doesn't count against the session's capacity.
SELECT count(*) FROM game_session_peer
WHERE session_id   = sqlc.arg('session_id')
  AND player_id != sqlc.arg('exclude_user_id')
  AND last_seen    > now() - interval '30 seconds';

-- name: DeleteGameSessionPeer :exec
DELETE FROM game_session_peer
WHERE session_id  = sqlc.arg('session_id')
  AND player_id = sqlc.arg('player_id');

-- name: DeleteAllGameSessionPeers :exec
-- Used when the host ends the session so peer rows don't linger until GC.
DELETE FROM game_session_peer
WHERE session_id = sqlc.arg('session_id');
