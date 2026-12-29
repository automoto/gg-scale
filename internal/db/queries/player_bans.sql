-- Tenant-wide player bans. tenant_player_bans has no RLS, so every query
-- filters tenant_id explicitly. Enforcement runs in both tenant Pool.Q and
-- account BootstrapQ contexts.

-- name: CreateTenantPlayerBan :exec
INSERT INTO tenant_player_bans (tenant_id, player_account_id, reason, created_by)
VALUES (sqlc.arg(tenant_id), sqlc.arg(player_account_id), sqlc.narg(reason), sqlc.narg(created_by))
ON CONFLICT (tenant_id, player_account_id)
DO UPDATE SET reason = sqlc.narg(reason), created_by = sqlc.narg(created_by), created_at = now();

-- name: DeleteTenantPlayerBan :execrows
DELETE FROM tenant_player_bans
WHERE tenant_id = sqlc.arg(tenant_id)
  AND player_account_id = sqlc.arg(player_account_id);

-- name: IsAccountBannedInTenant :one
SELECT id FROM tenant_player_bans
WHERE tenant_id = sqlc.arg(tenant_id)
  AND player_account_id = sqlc.arg(player_account_id)
LIMIT 1;

-- name: IsPlayerBannedByTenant :one
-- Enforcement helper: is the player banned in its own tenant? A ban is for a
-- player account. It applies to a player with the link to that account, and
-- to a player whose proven email is the proven address of that account: a
-- code typed in a game never links a player to an account that exists, so
-- most players of a person have no link. It also applies to a player with the
-- ID or the address of a purged player that was banned or disabled. Runs in a
-- tenant Pool.Q (project_players RLS-filtered). Returns pgx.ErrNoRows when not
-- banned.
SELECT b.id
FROM project_players u
JOIN player_accounts a
  ON a.id = u.player_account_id
  OR (a.email = u.email AND a.email_verified_at IS NOT NULL AND u.email_verified_at IS NOT NULL)
JOIN tenant_player_bans b
  ON b.player_account_id = a.id
 AND b.tenant_id = u.tenant_id
WHERE u.id = sqlc.arg(player_id)
  AND u.deleted_at IS NULL
UNION ALL
SELECT k.id
FROM project_players u
JOIN purged_player_identities k
  ON k.tenant_id = u.tenant_id
 AND k.project_id = u.project_id
 AND k.identity_hash IN (
     purged_identity_hash(u.project_id, 'id', u.external_id),
     purged_identity_hash(u.project_id, 'email', CASE WHEN u.email_verified_at IS NOT NULL THEN lower(u.email::text) END))
WHERE u.id = sqlc.arg(player_id)
  AND u.deleted_at IS NULL
  AND (k.player_account_id IS NULL OR EXISTS (
      SELECT 1 FROM tenant_player_bans b
      WHERE b.tenant_id = k.tenant_id AND b.player_account_id = k.player_account_id))
LIMIT 1;

-- name: KeepBlockedIdentities :exec
-- Keeps the hashes of the players that wait for deletion and are banned, or that
-- an admin disabled. The purge calls it, and so does each ban, each disable and
-- each delete request: during an update, a server of the previous release can do
-- the purge, and it keeps nothing. Migration 0090 has the same statement for the
-- players that are blocked and wait at that time. A player that disabled itself
-- has an audit row of the same transaction. A generated ID never comes back.
INSERT INTO purged_player_identities (tenant_id, project_id, player_id, player_account_id, identity_hash)
SELECT p.tenant_id, p.project_id, p.id, blocked.account_id, i.identity_hash
FROM project_players p
CROSS JOIN LATERAL (
    SELECT b.player_account_id AS account_id
    FROM player_accounts a
    JOIN tenant_player_bans b ON b.player_account_id = a.id AND b.tenant_id = p.tenant_id
    WHERE a.id = p.player_account_id
       OR (a.email = p.email AND a.email_verified_at IS NOT NULL AND p.email_verified_at IS NOT NULL)
    UNION ALL
    SELECT NULL::uuid
    WHERE p.disabled_at <> p.delete_requested_at
      AND NOT EXISTS (
          SELECT 1 FROM audit_log l
          WHERE l.tenant_id = p.tenant_id AND l.actor_user_id = p.id
            AND l.action = 'auth.disable' AND l.occurred_at = p.disabled_at)
) blocked
CROSS JOIN LATERAL (
    SELECT purged_identity_hash(p.project_id, 'id', p.external_id) AS identity_hash
    WHERE (CASE WHEN p.identity_kind IS NULL OR (p.external_id LIKE 'steam:%' AND p.identity_kind <> 'steam')
                THEN player_identity_kind_from_history(p.tenant_id, p.id, p.external_id)
                ELSE p.identity_kind
           END) <> 'generated'
    UNION ALL
    SELECT purged_identity_hash(p.project_id, 'email', lower(p.email::text))
    WHERE p.email IS NOT NULL AND p.email_verified_at IS NOT NULL
) i
WHERE p.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND p.id = ANY(sqlc.arg(ids)::bigint[])
  AND p.delete_requested_at IS NOT NULL
ON CONFLICT DO NOTHING;

-- name: ListBlockedPeople :many
-- The bans of the tenant, and the purged players of the project that an admin
-- had disabled, the newest first. ref is the account ID or the player ID.
SELECT kind, ref, email, reason, created_at::timestamptz AS created_at
FROM (
    SELECT 'account'::text AS kind, b.player_account_id::text AS ref, a.email::text AS email,
           COALESCE(b.reason, '')::text AS reason, b.created_at
    FROM tenant_player_bans b
    JOIN player_accounts a ON a.id = b.player_account_id
    WHERE b.tenant_id = sqlc.arg(tenant_id)
    UNION ALL
    SELECT 'player', k.player_id::text, '', '', min(k.created_at)
    FROM purged_player_identities k
    WHERE k.tenant_id = sqlc.arg(tenant_id)
      AND k.project_id = sqlc.arg(project_id)
      AND k.player_account_id IS NULL
      -- Such a player is still in the list of players.
      AND NOT EXISTS (SELECT 1 FROM project_players p WHERE p.id = k.player_id)
    GROUP BY k.player_id
) blocked
WHERE sqlc.narg(search)::text IS NULL
   OR strpos(lower(email), lower(sqlc.narg(search)::text)) > 0
   OR (kind = 'player' AND ref = sqlc.narg(search)::text)
ORDER BY created_at DESC, ref
LIMIT sqlc.arg(lim) OFFSET sqlc.arg(off);

-- name: LiftPurgedPlayerBlock :execrows
DELETE FROM purged_player_identities
WHERE tenant_id = sqlc.arg(tenant_id)
  AND project_id = sqlc.arg(project_id)
  AND player_id = sqlc.arg(player_id)
  AND player_account_id IS NULL;

-- name: LockPlayerAccount :exec
-- Row lock on a player account until the commit. A tenant ban and an invite
-- accept take it before they read or write a ban, and a game verify takes it
-- in ClaimVerifiedPlayerAccount before its ban check, so these requests run
-- one after the other for one account. NO KEY: it does not block the
-- foreign-key lock of a row that points at the account.
SELECT id FROM player_accounts WHERE id = sqlc.arg(id) FOR NO KEY UPDATE;

-- name: LockPlayerAccountByEmail :exec
-- The same lock for the account of an address, when there is one. A request
-- that writes the account and the player takes the account first, as a ban
-- does.
SELECT id FROM player_accounts WHERE email = sqlc.arg(email) FOR NO KEY UPDATE;

-- name: LockPlayerForBan :exec
-- The player row, after the accounts of the player: the order of an email
-- change. With this lock the player keeps its link and its address.
SELECT id FROM project_players WHERE id = sqlc.arg(id) FOR NO KEY UPDATE;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: BumpPlayerSessionEpoch :exec
-- Single player (project disable path).
UPDATE project_players
SET session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id);

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: BumpAccountPlayerEpochsInTenant :many
-- Bump every player of an account within a tenant (tenant-ban path), so all
-- their live JWTs are rejected at server-verify immediately. The players are
-- the ones that IsPlayerBannedByTenant bans: the link, or the proven
-- address. Returns the bumped player ids so the caller can drop their cached
-- epochs.
UPDATE project_players p
SET session_epoch = p.session_epoch + 1
FROM player_accounts a
WHERE a.id = sqlc.arg(player_account_id)
  AND p.tenant_id = sqlc.arg(tenant_id)
  AND (p.player_account_id = a.id
       OR (p.email = a.email AND a.email_verified_at IS NOT NULL AND p.email_verified_at IS NOT NULL))
RETURNING p.id;
