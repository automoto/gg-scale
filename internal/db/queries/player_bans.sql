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
-- most players of a person have no link. Runs in a tenant Pool.Q
-- (project_players RLS-filtered). Returns pgx.ErrNoRows when not banned.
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
LIMIT 1;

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
