-- Per-project player deletion: account-portal request/cancel plus the purge
-- sweep. The portal queries run under BootstrapQ with app.tenant_id set for
-- the link's tenant (same pattern as UnlinkPlayerFromAccount); the sweep runs
-- per tenant under Pool.Q. The account guard stops one account from deleting
-- another account's player.

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: RequestPlayerDeleteByAccount :one
-- Portal-side delete request: disables the player (keeping an earlier
-- suspension timestamp intact) and stamps delete_requested_at with the same
-- now() so cancel can tell the two apart. 0 rows = not this account's player
-- or already pending.
UPDATE project_players
SET delete_requested_at = now(),
    disabled_at   = COALESCE(disabled_at, now()),
    session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id)
  AND player_account_id = sqlc.arg(player_account_id)
  AND deleted_at IS NULL
  AND delete_requested_at IS NULL
RETURNING delete_requested_at;

-- name: CancelPlayerDeleteByAccount :execrows
-- Clears the pending request; lifts the disable only when the request created
-- it (disabled_at = delete_requested_at), so a pre-existing admin suspension
-- survives the cancel. An admin's request is not the player's to cancel.
-- 0 rows = no pending player request (or already purged).
UPDATE project_players
SET disabled_at = CASE WHEN disabled_at = delete_requested_at THEN NULL ELSE disabled_at END,
    delete_requested_at = NULL
WHERE id = sqlc.arg(id)
  AND player_account_id = sqlc.arg(player_account_id)
  AND deleted_at IS NULL
  AND delete_requested_at IS NOT NULL
  AND NOT delete_requested_by_admin;

-- name: DeletePlayerGameSessionSignals :exec
-- from/to player columns carry no foreign keys, and signals in a surviving
-- session outlive the player-row cascade. Remove every signal the purged
-- players sent or were addressed by, so no player IDs or SDP payloads remain
-- after the purge (the 2-minute TTL GC is not guaranteed to have run).
DELETE FROM game_session_signal
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND (from_player_id = ANY(sqlc.arg(ids)::bigint[])
       OR to_player_id = ANY(sqlc.arg(ids)::bigint[]));

-- name: DeleteInvitationsOfPlayers :exec
-- A normal invite has only the address and no player ID, so no cascade
-- removes it. A custom token can have the address only in the external ID; the
-- cast makes the comparison ignore case, as for email. Run this before the
-- player rows go.
DELETE FROM player_invitations i
USING project_players p
CROSS JOIN LATERAL (VALUES (p.email), (p.external_id::citext)) AS address(email)
WHERE i.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND p.tenant_id = i.tenant_id
  AND p.id = ANY(sqlc.arg(ids)::bigint[])
  AND i.project_id = p.project_id
  AND i.email = address.email;

-- name: ListPlayersDueForPurge :many
-- One purge batch for the current tenant. FOR UPDATE serializes against a
-- racing cancel: the cancel either holds the row first (this batch skips it)
-- or blocks until the delete commits and reports "no pending deletion".
-- SKIP LOCKED: the purge already holds the tenant lock, and a sign-up locks a
-- player row before the tenant, so waiting here could deadlock. A skipped row
-- waits for the next sweep. deleted_at is returned so the caller only releases quota slots
-- for rows that ever held one.
SELECT id, project_id, delete_requested_at, deleted_at
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND delete_requested_at IS NOT NULL
  AND delete_requested_at <= sqlc.arg(cutoff)::timestamptz
ORDER BY id
LIMIT sqlc.arg(batch)
FOR UPDATE SKIP LOCKED;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: HardDeletePlayers :execrows
-- The point of no return: FK cascades remove sessions, presence, leaderboard
-- entries, storage objects, matchmaking tickets, invites, and hosted game
-- sessions; audit_log rows survive with actor_user_id set NULL.
DELETE FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = ANY(sqlc.arg(ids)::bigint[]);

-- name: BackfillPlayerIdentityKindBatch :execrows
-- One batch of the identity_kind backfill for the current tenant (migration
-- 0067): players with no stored kind get it from their history. SKIP LOCKED:
-- a row that a request holds waits for the next sweep. NO KEY: the update
-- changes no key column, so a sign-in that inserts a session for a player of
-- the batch does not wait. MATERIALIZED: the batch is read once, so the
-- update never passes its bound.
WITH batch AS MATERIALIZED (
    SELECT u.id
    FROM project_players u
    WHERE u.tenant_id = current_setting('app.tenant_id', true)::bigint
      AND u.identity_kind IS NULL
    ORDER BY u.id
    LIMIT sqlc.arg(batch)
    FOR NO KEY UPDATE SKIP LOCKED
)
UPDATE project_players p
SET identity_kind = player_identity_kind_from_history(p.tenant_id, p.id, p.external_id)
FROM batch
WHERE p.id = batch.id;
