-- Control-panel-side player management queries. Privileged: the control panel
-- runs them as platform/tenant admin via BootstrapQ, so we filter by
-- tenant_id explicitly rather than relying on RLS.

-- name: ListPlayersForProject :many
SELECT
    u.id,
    u.external_id,
    coalesce(u.email, '')::text AS email,
    u.email_verified_at,
    u.disabled_at,
    u.delete_requested_at,
    u.created_at
FROM project_players u
JOIN projects p ON p.id = u.project_id
WHERE p.tenant_id = sqlc.arg(tenant_id)
  AND u.project_id = sqlc.arg(project_id)
  AND u.deleted_at IS NULL
  AND (sqlc.narg(email_filter)::text IS NULL OR coalesce(u.email, '')::text ILIKE '%' || sqlc.narg(email_filter)::text || '%')
ORDER BY u.created_at DESC, u.id DESC
LIMIT sqlc.arg(lim) OFFSET sqlc.arg(off);

-- name: GetPlayerForProject :one
-- Enriched with the linked global account: remote addresses (project admins
-- may read them; publishable keys never) and tenant-ban status. player_accounts
-- and tenant_player_bans are global (no RLS), so the LEFT JOINs resolve under
-- the tenant Pool.Q used by the control panel.
SELECT
    u.id,
    u.external_id,
    coalesce(u.email, '')::text AS email,
    u.email_verified_at,
    u.disabled_at,
    u.delete_requested_at,
    u.delete_requested_by_admin,
    u.created_at,
    u.tenant_id,
    u.project_id,
    u.player_account_id,
    a.remote_addr_ip_lan,
    a.remote_addr_ip_public,
    a.remote_addr_dns,
    a.remote_addr_iroh,
    -- The player account of the proven address of the player, when it is not
    -- the link. A code typed in a game never links a player to an account
    -- that exists, so the two can differ. A ban from the page of this player
    -- is for both.
    (
        SELECT va.id
        FROM player_accounts va
        WHERE va.email = u.email
          AND va.email_verified_at IS NOT NULL
          AND u.email_verified_at IS NOT NULL
          AND va.id IS DISTINCT FROM u.player_account_id
    ) AS address_account_id,
    -- The same rule as IsPlayerBannedByTenant: the link, or the proven address.
    (EXISTS (
        SELECT 1
        FROM tenant_player_bans b
        JOIN player_accounts ba ON ba.id = b.player_account_id
        WHERE b.tenant_id = p.tenant_id
          AND (ba.id = u.player_account_id
               OR (ba.email = u.email AND ba.email_verified_at IS NOT NULL AND u.email_verified_at IS NOT NULL))
    ))::boolean AS tenant_banned
FROM project_players u
JOIN projects p ON p.id = u.project_id
LEFT JOIN player_accounts a ON a.id = u.player_account_id
WHERE p.tenant_id = sqlc.arg(tenant_id)
  AND u.project_id = sqlc.arg(project_id)
  AND u.id = sqlc.arg(id)
  AND u.deleted_at IS NULL;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: SetPlayerDisabledInProject :execrows
-- Project-level disable (NOT tenant-wide — a tenant-wide ban lives in
-- tenant_player_bans). Bumps session_epoch so live JWTs are rejected at
-- server-verify immediately. A player with a pending delete request can be
-- disabled, so that the purge keeps the person out, but not enabled: 0 rows on
-- an existing player means "cancel the deletion first".
UPDATE project_players
SET disabled_at   = sqlc.arg(disabled_at),
    session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id)
  AND project_id = sqlc.arg(project_id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND deleted_at IS NULL
  AND (delete_requested_at IS NULL OR sqlc.arg(disabled_at)::timestamptz IS NOT NULL);

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: RequestPlayerDeleteInProject :one
-- Admin-side delete request: disables the player (keeping an earlier
-- suspension timestamp intact) and stamps delete_requested_at with the same
-- now() so cancel can tell the two apart. Marks the request as the admin's,
-- so the player cannot cancel it. A pending player request becomes the admin's
-- and keeps its time stamp, so the purge time does not move. 0 rows = gone or
-- already the admin's.
UPDATE project_players
SET delete_requested_at = COALESCE(delete_requested_at, now()),
    delete_requested_by_admin = true,
    disabled_at   = COALESCE(disabled_at, now()),
    session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id)
  AND project_id = sqlc.arg(project_id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND deleted_at IS NULL
  AND NOT delete_requested_by_admin
RETURNING delete_requested_at;

-- name: CancelPlayerDeleteInProject :execrows
-- Clears the pending request; lifts the disable only when the request created
-- it (disabled_at = delete_requested_at), so a pre-existing admin suspension
-- survives the cancel. SET expressions read pre-update values, so the CASE
-- sees delete_requested_at before it is cleared.
UPDATE project_players
SET disabled_at = CASE WHEN disabled_at = delete_requested_at THEN NULL ELSE disabled_at END,
    delete_requested_at = NULL,
    delete_requested_by_admin = false
WHERE id = sqlc.arg(id)
  AND project_id = sqlc.arg(project_id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND deleted_at IS NULL
  AND delete_requested_at IS NOT NULL;

-- name: ListPlayersPageForProject :many
-- One page of the live players of a project for the management API. Keyset
-- paginated on id, newest first. before_id 0 starts at the newest player.
-- player_id and external_id are exact-match filters (0 and '' mean no filter).
-- The caller reads one row more than the page. display_name rides along from
-- the linked global account; the handler leaves it out without players:pii.
SELECT
    u.id,
    u.external_id,
    coalesce(u.email, '')::text AS email,
    coalesce(a.display_name, '')::text AS display_name,
    u.email_verified_at,
    u.disabled_at,
    u.delete_requested_at,
    u.created_at
FROM project_players u
LEFT JOIN player_accounts a ON a.id = u.player_account_id
WHERE u.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND u.project_id = sqlc.arg(project_id)
  AND u.deleted_at IS NULL
  AND (sqlc.arg(player_id)::bigint = 0 OR u.id = sqlc.arg(player_id)::bigint)
  AND (sqlc.arg(external_id)::text = '' OR u.external_id = sqlc.arg(external_id)::text)
  AND (sqlc.arg(before_id)::bigint = 0 OR u.id < sqlc.arg(before_id)::bigint)
ORDER BY u.id DESC
LIMIT sqlc.arg(row_limit);
