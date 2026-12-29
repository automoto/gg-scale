-- name: UpsertPresence :exec
-- A row whose time has ended starts again as a row with no live connection. The
-- next check of the live connections adds the connection.
INSERT INTO presence (tenant_id, player_id, status, session_id, updated_at)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg('player_id'),
    sqlc.arg('status'),
    sqlc.arg('session_id'),
    now()
)
ON CONFLICT (tenant_id, player_id)
DO UPDATE SET
    status     = EXCLUDED.status,
    session_id = EXCLUDED.session_id,
    connection_id = CASE WHEN presence.online_until <= now() THEN NULL ELSE presence.connection_id END,
    online_until = CASE WHEN presence.online_until <= now() THEN NULL ELSE presence.online_until END,
    updated_at = now();

-- name: EndPresence :exec
-- The connection closed. A newer connection of the player keeps the row online:
-- it has its own id in the row, or writes it at the next check.
UPDATE presence
SET online_until = now() + make_interval(secs => sqlc.arg(offline_after_seconds)::float8)
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND player_id = sqlc.arg(player_id)
  AND (connection_id IS NULL OR connection_id = sqlc.arg(connection_id)::text);

-- name: PresenceWentOffline :one
SELECT EXISTS (
    SELECT 1 FROM presence
    WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
      AND player_id = sqlc.arg(player_id)
      AND (connection_id IS NULL OR connection_id = sqlc.arg(connection_id)::text)
      AND online_until <= now()
      AND status <> 'offline'
);

-- name: ListPresenceForUsers :many
-- ended: the last live connection of the player closed, so it is offline and
-- status and session_id are old. A row that never had a live connection ends one
-- day after the player set it, for example a row of an earlier release, or one
-- whose server stopped before its first check.
SELECT player_id, status, session_id,
       (COALESCE(online_until, updated_at + interval '1 day') <= now())::boolean AS ended
FROM presence
WHERE tenant_id   = current_setting('app.tenant_id', true)::bigint
  AND player_id = ANY(sqlc.arg('player_ids')::bigint[]);
