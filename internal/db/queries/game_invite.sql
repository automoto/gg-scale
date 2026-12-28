-- name: GetPlayerIDByEmail :one
-- The player that has this proven email in the project: a game invite
-- recipient, and the "address is taken" check of signup, link and profile.
SELECT id FROM project_players
WHERE tenant_id  = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg('project_id')
  AND email      = sqlc.arg('email')
  AND email_verified_at IS NOT NULL
  AND deleted_at IS NULL;

-- name: CreateGameInvite :one
INSERT INTO game_invite (tenant_id, project_id, from_player_id, to_player_id, session_id, join_code, expires_at)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg('project_id'),
    sqlc.arg('from_player_id'),
    sqlc.arg('to_player_id'),
    sqlc.arg('session_id'),
    sqlc.arg('join_code'),
    sqlc.arg('expires_at')
)
RETURNING id;

-- name: DeleteGameInvite :execrows
-- Either sender (cancel) or recipient (decline/dismiss) may delete an invite.
DELETE FROM game_invite
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id        = sqlc.arg('id')
  AND (from_player_id = sqlc.arg('caller_id') OR to_player_id = sqlc.arg('caller_id'));

-- name: ListPendingGameInvites :many
-- Returns unexpired invites for the target user, enriched with the sender's
-- email and optional xuid for display. An invite between two players of whom
-- one blocked the other is left out.
SELECT
    gi.id,
    gi.from_player_id,
    gi.session_id,
    gi.join_code,
    gi.expires_at,
    COALESCE(u.email::text, '')::text AS from_email,
    u.xuid                            AS from_xuid
FROM game_invite gi
LEFT JOIN project_players u ON u.id = gi.from_player_id
WHERE gi.tenant_id   = current_setting('app.tenant_id', true)::bigint
  AND gi.to_player_id  = sqlc.arg('to_player_id')
  AND gi.expires_at  > now()
  AND NOT EXISTS (
      SELECT 1
      FROM project_players a
      JOIN project_players b ON b.id = gi.to_player_id
      JOIN friend_edges f ON f.status = 'blocked'
       AND ((f.from_account_id = a.player_account_id AND f.to_account_id = b.player_account_id)
         OR (f.from_account_id = b.player_account_id AND f.to_account_id = a.player_account_id))
      WHERE a.id = gi.from_player_id)
ORDER BY gi.id ASC;

-- name: CountPendingGameInviteForSessionPlayer :one
-- Whether an unexpired invite exists for (session, recipient) in the caller's
-- tenant. Gates joining/resolving a private session by a non-member. A block
-- after the invite ends its use, and so does a block between the recipient and
-- the host: another member can send the invite, and the session shows the
-- network address of the host.
SELECT count(*) FROM game_invite gi
WHERE gi.tenant_id    = current_setting('app.tenant_id', true)::bigint
  AND gi.session_id   = sqlc.arg('session_id')
  AND gi.to_player_id = sqlc.arg('to_player_id')
  AND gi.expires_at   > now()
  AND NOT EXISTS (
      SELECT 1
      FROM project_players a
      JOIN project_players b ON b.id = gi.to_player_id
      JOIN friend_edges f ON f.status = 'blocked'
       AND ((f.from_account_id = a.player_account_id AND f.to_account_id = b.player_account_id)
         OR (f.from_account_id = b.player_account_id AND f.to_account_id = a.player_account_id))
      WHERE a.id = gi.from_player_id
         OR a.id = (SELECT gs.host_player_id FROM game_session gs WHERE gs.id = gi.session_id));

-- name: DeleteExpiredGameInvitesForTenant :execrows
-- Removes invites past their expiry for the current tenant. Called per
-- tenant by the GC goroutine.
DELETE FROM game_invite
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND expires_at < now();
