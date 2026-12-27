-- name: CountActiveSignalMembers :one
-- Counts how many of the given players are ACTIVE members (last_seen within
-- 30 s, matching ListGameSessionPeers/CountActiveGameSessionPeers) of an
-- open, unexpired session in this project. The signal handlers pass both
-- endpoints for a send (expecting 2) or just the caller for a poll
-- (expecting 1), so the count defines "both peers are in the same live
-- session" without diverging from the roster the clients themselves see. It is 0
-- when one of the players blocked another.
SELECT count(DISTINCT p.player_id)
FROM game_session_peer p
JOIN game_session s ON s.id = p.session_id
WHERE s.id = sqlc.arg('session_id')
  AND s.project_id = sqlc.arg('project_id')
  AND s.state <> 'ended'
  AND s.expires_at > now()
  AND p.last_seen > now() - interval '30 seconds'
  AND p.player_id = ANY(sqlc.arg('player_ids')::bigint[])
  AND NOT EXISTS (
      SELECT 1
      FROM project_players a
      JOIN project_players b ON b.id = ANY(sqlc.arg('player_ids')::bigint[])
      JOIN friend_edges f ON f.status = 'blocked'
       AND f.from_account_id = a.player_account_id AND f.to_account_id = b.player_account_id
      WHERE a.id = ANY(sqlc.arg('player_ids')::bigint[]));

-- name: LockSignalRecipient :exec
-- Take this before the insert. The recipient reads with the highest id as its
-- position, so the ids of one recipient must commit in their order.
SELECT pg_advisory_xact_lock(hashtextextended('game_session_signal', sqlc.arg('to_player_id')::bigint));

-- name: InsertGameSessionSignal :one
INSERT INTO game_session_signal
    (tenant_id, session_id, from_player_id, to_player_id, negotiation_id, kind, payload)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg('session_id'),
    sqlc.arg('from_player_id'),
    sqlc.arg('to_player_id'),
    sqlc.arg('negotiation_id'),
    sqlc.arg('kind'),
    sqlc.arg('payload')
)
RETURNING id;

-- name: DeleteExpiredGameSessionSignalsForTenant :execrows
-- Removes signals past their two-minute expiry for the current tenant. Called
-- per tenant by the game-session GC sweep so long-lived sessions don't
-- accumulate expired rows (session/tenant deletion already cascades the rest).
DELETE FROM game_session_signal
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND expires_at < now();

-- name: ListGameSessionSignalsForRecipient :many
-- Recipient-scoped, cursor-ordered, unexpired signals. The to_player_id filter
-- plus RLS ensure a player only ever reads signals addressed to them, and the
-- id > after_id cursor makes repeat polls return only new signals. A signal that
-- was sent before a block is left out.
SELECT s.id, s.from_player_id, s.to_player_id, s.negotiation_id, s.kind, s.payload, s.created_at
FROM game_session_signal s
WHERE s.session_id = sqlc.arg('session_id')
  AND s.to_player_id = sqlc.arg('to_player_id')
  AND s.id > sqlc.arg('after_id')
  AND s.expires_at > now()
  AND NOT EXISTS (
      SELECT 1
      FROM project_players a
      JOIN project_players b ON b.id = s.to_player_id
      JOIN friend_edges f ON f.status = 'blocked'
       AND ((f.from_account_id = a.player_account_id AND f.to_account_id = b.player_account_id)
         OR (f.from_account_id = b.player_account_id AND f.to_account_id = a.player_account_id))
      WHERE a.id = s.from_player_id)
ORDER BY s.id ASC
LIMIT 64;
