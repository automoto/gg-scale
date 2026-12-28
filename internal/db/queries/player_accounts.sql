-- Global player accounts. Platform-global (no tenant RLS): every query here is
-- run through db.Pool.BootstrapQ.

-- name: CreatePlayerAccount :one
-- Creates an unverified account with its first verification code inlined.
-- Fails on the UNIQUE email constraint if an account already exists.
INSERT INTO player_accounts (
    email, password_hash, display_name,
    email_verification_code_hash, email_verification_salt,
    email_verification_expires_at, email_verification_last_sent_at
)
VALUES (
    sqlc.arg(email), sqlc.arg(password_hash), sqlc.narg(display_name),
    sqlc.arg(code_hash), sqlc.arg(code_salt), sqlc.arg(expires_at), now()
)
RETURNING id, email::text AS email, created_at;

-- name: ClaimVerifiedPlayerAccount :execrows
-- Race-safe half of find-or-create for a proven email (the caller re-reads
-- after this, so a concurrent creator's row is picked up); ON CONFLICT never
-- aborts the surrounding transaction. An unverified row is claimed: whoever
-- created it never proved the email, so the password of the caller replaces
-- theirs and the row's pending code and display name are cleared. A verify in
-- a game gives a NULL password: the password typed in a game never opens the
-- player website. A verified row is left alone.
-- Returns 1 when it made the row or claimed an unverified row, and 0 when a
-- verified player account exists. A verify in a game links the player only
-- on 1.
INSERT INTO player_accounts (email, password_hash, email_verified_at)
VALUES (sqlc.arg(email), sqlc.arg(password_hash), now())
ON CONFLICT (email) DO UPDATE SET
    password_hash = EXCLUDED.password_hash,
    email_verified_at = now(),
    display_name = NULL,
    email_verification_code_hash = NULL,
    email_verification_salt = NULL,
    email_verification_expires_at = NULL,
    session_epoch = player_accounts.session_epoch + 1,
    updated_at = now()
WHERE player_accounts.email_verified_at IS NULL;

-- name: FindVerifiedAccountIDByEmail :one
SELECT id FROM player_accounts WHERE email = sqlc.arg(email) AND email_verified_at IS NOT NULL;

-- name: CreateVerifiedPlayerAccount :one
-- Creates an already-verified account (used by invite acceptance, where the
-- magic link delivered to the invited inbox proves email ownership).
INSERT INTO player_accounts (email, password_hash, display_name, email_verified_at)
VALUES (sqlc.arg(email), sqlc.arg(password_hash), sqlc.narg(display_name), now())
RETURNING id;

-- name: GetPlayerAccountByEmail :one
SELECT
    id,
    email::text AS email,
    password_hash,
    display_name,
    email_verified_at,
    disabled_at,
    session_epoch
FROM player_accounts
WHERE email = sqlc.arg(email);

-- name: GetPlayerAccountByID :one
SELECT
    id,
    email::text AS email,
    display_name,
    email_verified_at,
    disabled_at,
    session_epoch,
    created_at
FROM player_accounts
WHERE id = sqlc.arg(id);

-- name: GetPlayerAccountVerificationState :one
-- Row lock: a verify request and a request for a new code each run in one
-- transaction from this read to their last write, so no other request
-- changes the counters between the read and the write. NO KEY: it blocks
-- every UPDATE of the row but not the foreign-key lock of a row that points
-- at this one.
SELECT
    id,
    email::text AS email,
    email_verified_at,
    email_verification_code_hash,
    email_verification_salt,
    email_verification_expires_at,
    email_verification_attempts,
    email_verification_lifetime_attempts,
    email_verification_locked_until,
    email_verification_last_sent_at,
    session_epoch
FROM player_accounts
WHERE id = sqlc.arg(id)
FOR NO KEY UPDATE;

-- name: SetPlayerAccountVerificationCode :exec
UPDATE player_accounts
SET email_verification_code_hash    = sqlc.arg(code_hash),
    email_verification_salt         = sqlc.arg(code_salt),
    email_verification_expires_at   = sqlc.arg(expires_at),
    email_verification_attempts     = 0,
    email_verification_last_sent_at = now(),
    updated_at                      = now()
WHERE id = sqlc.arg(id);

-- name: RestorePlayerAccountVerificationCode :exec
-- Undo a code reservation only when it is still the code whose delivery
-- failed. A concurrent request that installed a newer code must win.
UPDATE player_accounts
SET email_verification_code_hash    = sqlc.narg(previous_code_hash)::bytea,
    email_verification_salt         = sqlc.narg(previous_code_salt)::bytea,
    email_verification_expires_at   = sqlc.narg(previous_expires_at)::timestamptz,
    email_verification_attempts     = sqlc.arg(previous_attempts),
    email_verification_last_sent_at = sqlc.narg(previous_last_sent_at)::timestamptz,
    updated_at                      = now()
WHERE id = sqlc.arg(id)
  AND email_verification_code_hash = sqlc.arg(expected_code_hash)::bytea;

-- name: DeleteUndeliveredPlayerAccount :execrows
-- Remove a new account whose first verification email failed. The code guard
-- keeps a concurrent signup that installed a newer code.
DELETE FROM player_accounts
WHERE id = sqlc.arg(id)
  AND email_verified_at IS NULL
  AND email_verification_code_hash = sqlc.arg(expected_code_hash)::bytea;

-- name: StampPlayerAccountExistsNotice :execrows
-- One "account exists" notice for each account in a cooldown. A signup with
-- the address of an account can mail its owner, so without it repeated
-- signups flood the inbox. The column also starts the resend cooldown of the
-- verify code, so an account whose code went out less than a cooldown ago gets
-- no notice. 0 rows: inside the cooldown.
UPDATE player_accounts
SET email_verification_last_sent_at = sqlc.arg(now)::timestamptz
WHERE id = sqlc.arg(id)
  AND (email_verification_last_sent_at IS NULL
       OR email_verification_last_sent_at <= sqlc.arg(sent_before)::timestamptz);

-- name: ReleasePlayerAccountExistsNotice :exec
-- Give back the notice slot when its mail failed, so the next signup tries
-- again and answers like a new address. Before the stamp the value was empty
-- or older than the cooldown, so empty gives each reader the same answer. A
-- newer stamp is kept.
UPDATE player_accounts
SET email_verification_last_sent_at = NULL
WHERE id = sqlc.arg(id)
  AND email_verification_last_sent_at = sqlc.arg(stamped_at)::timestamptz;

-- name: ReservePlayerAccountVerifyAttempt :one
-- Atomic check-and-bump; returns 0 rows when already at the per-code cap.
UPDATE player_accounts
SET email_verification_attempts          = email_verification_attempts + 1,
    email_verification_lifetime_attempts = email_verification_lifetime_attempts + 1
WHERE id = sqlc.arg(id)
  AND email_verification_attempts < sqlc.arg(max_attempts)::int
RETURNING email_verification_attempts, email_verification_lifetime_attempts;

-- name: LockPlayerAccountVerification :exec
UPDATE player_accounts
SET email_verification_locked_until = sqlc.arg(locked_until)::timestamptz
WHERE id = sqlc.arg(id);

-- name: ClearPlayerAccountVerificationLock :exec
-- The ClearPlayerVerificationLock twin for player accounts.
UPDATE player_accounts
SET email_verification_lifetime_attempts = 0,
    email_verification_locked_until      = NULL
WHERE id = sqlc.arg(id);

-- name: MarkPlayerAccountVerified :execrows
-- Only a row that nobody verified. The caller read the code of the row in an
-- earlier statement, and a verify in a game can claim the row between that
-- read and this write. Zero rows means that the row is verified already: the
-- caller must not give a session for it.
UPDATE player_accounts
SET email_verified_at            = now(),
    email_verification_code_hash = NULL,
    email_verification_salt      = NULL,
    email_verification_expires_at = NULL,
    email_verification_attempts  = 0,
    updated_at                   = now()
WHERE id = sqlc.arg(id)
  AND email_verified_at IS NULL;

-- name: CreatePlayerAccountPasswordReset :exec
INSERT INTO player_account_password_resets (player_account_id, token_hash, expires_at)
VALUES (sqlc.arg(player_account_id), sqlc.arg(token_hash), sqlc.arg(expires_at));

-- name: PeekPlayerAccountPasswordReset :one
-- Read-only validity probe for the GET form page; ConsumePlayerAccountPasswordReset
-- is the single-use gate on the actual POST.
SELECT player_account_id
FROM player_account_password_resets
WHERE token_hash = sqlc.arg(token_hash)
  AND used_at IS NULL
  AND expires_at > now();

-- name: ConsumePlayerAccountPasswordReset :one
-- Atomic single-use consume: 0 rows means unknown, expired, or already used.
UPDATE player_account_password_resets
SET used_at = now()
WHERE token_hash = sqlc.arg(token_hash)
  AND used_at IS NULL
  AND expires_at > now()
RETURNING player_account_id;

-- name: InvalidatePlayerAccountPasswordResets :exec
-- Burns every outstanding reset link for the account. Run in the same
-- transaction as any password change so an older emailed link cannot reset
-- the password again afterwards.
UPDATE player_account_password_resets
SET used_at = now()
WHERE player_account_id = sqlc.arg(player_account_id)
  AND used_at IS NULL;

-- name: DeleteExpiredPlayerAccountPasswordResets :execrows
-- Retention sweep (password_reset_gc): rows are inert once expired — every
-- lookup filters expires_at — so deleting them a day later is pure hygiene.
DELETE FROM player_account_password_resets
WHERE expires_at < now() - interval '1 day';

-- name: SetPlayerAccountPassword :exec
-- Password change bumps session_epoch so every outstanding account session is
-- invalidated on its next request.
UPDATE player_accounts
SET password_hash  = sqlc.arg(password_hash),
    session_epoch  = session_epoch + 1,
    updated_at     = now()
WHERE id = sqlc.arg(id);

-- name: BumpPlayerAccountSessionEpoch :one
-- The start of two-factor sign-in: a sign-in that read "two-factor is off"
-- gets a session that does not work. No row: the password is not the one the
-- caller compared.
UPDATE player_accounts
SET session_epoch = session_epoch + 1,
    updated_at    = now()
WHERE id = sqlc.arg(id)
  AND password_hash = sqlc.arg(compared_hash)::bytea
RETURNING session_epoch;

-- name: EndPlayerAccountSignIns :one
-- Stops each sign-in that is not complete, for example after an unlink of the
-- provider that it used.
UPDATE player_accounts
SET session_epoch = session_epoch + 1,
    updated_at    = now()
WHERE id = sqlc.arg(id)
RETURNING session_epoch;

-- name: SetPlayerAccountSessionEpoch :exec
-- Keeps the session that made an epoch bump.
UPDATE player_account_sessions
SET session_epoch = sqlc.arg(session_epoch)
WHERE refresh_hash = sqlc.arg(refresh_hash)
  AND player_account_id = sqlc.arg(player_account_id)
  AND revoked_at IS NULL;

-- name: SetPlayerAccountDisabled :exec
-- Platform-level disable. Bumps session_epoch to kill live sessions.
UPDATE player_accounts
SET disabled_at   = now(),
    session_epoch = session_epoch + 1,
    updated_at    = now()
WHERE id = sqlc.arg(id)
  AND disabled_at IS NULL;

-- name: SetPlayerAccountEnabled :exec
UPDATE player_accounts
SET disabled_at = NULL,
    updated_at  = now()
WHERE id = sqlc.arg(id);

-- name: CreatePlayerAccountSession :one
INSERT INTO player_account_sessions (
    player_account_id, refresh_hash, session_epoch, expires_at
)
VALUES (
    sqlc.arg(player_account_id), sqlc.arg(refresh_hash),
    sqlc.arg(session_epoch), sqlc.arg(expires_at)
)
RETURNING id;

-- name: GetPlayerAccountSession :one
-- Session lookup joins the account so the caller can enforce epoch match and
-- the disabled gate in one round-trip.
SELECT
    s.id,
    s.player_account_id,
    s.session_epoch    AS snapshot_epoch,
    s.expires_at,
    s.revoked_at,
    a.email::text      AS email,
    a.display_name,
    a.disabled_at,
    a.session_epoch    AS account_epoch,
    (a.password_hash IS NOT NULL)::boolean AS has_password
FROM player_account_sessions s
JOIN player_accounts a ON a.id = s.player_account_id
WHERE s.refresh_hash = sqlc.arg(refresh_hash);

-- name: LockPlayerAccountOfSession :exec
-- Holds the account row until the transaction ends, so a reset or a disable
-- waits for the write or stops it.
SELECT id
FROM player_accounts
WHERE id = (
    SELECT player_account_id
    FROM player_account_sessions
    WHERE refresh_hash = sqlc.arg(refresh_hash)
)
FOR NO KEY UPDATE;

-- name: IsLivePlayerAccountSession :one
-- Checks that the session can still act. Call it after
-- LockPlayerAccountOfSession as its own statement: a statement that waits for
-- the account row reads the session row from before the wait.
SELECT EXISTS (
SELECT 1
FROM player_accounts a
JOIN player_account_sessions s ON s.player_account_id = a.id
WHERE s.refresh_hash = sqlc.arg(refresh_hash)
  AND s.revoked_at IS NULL
  AND s.session_epoch = a.session_epoch
  AND a.disabled_at IS NULL
);

-- name: RevokePlayerAccountSession :exec
UPDATE player_account_sessions
SET revoked_at = now()
WHERE refresh_hash = sqlc.arg(refresh_hash)
  AND revoked_at IS NULL;

-- name: RevokeAllPlayerAccountSessions :exec
UPDATE player_account_sessions
SET revoked_at = now()
WHERE player_account_id = sqlc.arg(player_account_id)
  AND revoked_at IS NULL;

-- ListPlayerAccountLinkedProjects is intentionally NOT a sqlc query: it reads
-- the SECURITY DEFINER player_account_linked_projects(uuid) table-function,
-- which sqlc's analyzer can't resolve column types for. It is called via raw
-- tx.Query in internal/players (same approach as project_player_tenant).

-- name: LinkPlayerToAccount :exec
-- Tenant-scoped (run under Pool.Q with app.tenant_id set): attaches a
-- per-project player to a global account. Guarded by RLS on project_players.
-- Clears unlinked_at: a re-invite restores an unlinked player's access.
UPDATE project_players
SET player_account_id = sqlc.arg(player_account_id),
    unlinked_at = NULL
WHERE id = sqlc.arg(id)
  AND deleted_at IS NULL;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: UnlinkPlayerFromAccount :execrows
-- Player-initiated, non-destructive unlink. The row and its game data stay;
-- the account link goes inactive and player-credential auth is blocked
-- (unlinked_at filters on the auth queries). The epoch bump kills live access
-- tokens immediately; the caller also revokes the player's sessions. The
-- account guard stops one account from unlinking another account's player.
-- A pending deletion blocks the unlink: severing the link would remove the
-- portal's only cancellation path while the purge stays scheduled.
UPDATE project_players
SET player_account_id = NULL,
    unlinked_at = now(),
    session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id)
  AND player_account_id = sqlc.arg(player_account_id)
  AND deleted_at IS NULL
  AND delete_requested_at IS NULL;

-- name: BindPlayerLinkedEmail :execrows
-- Tenant-scoped: admin "link player" accept binds a proven email + global
-- account onto an existing (external-id) row, marking it verified. Guards, any
-- of which affecting 0 rows makes the caller treat the accept as a conflict:
--   * the email unique index may reject if another player already owns the
--     address;
--   * the account guard prevents clobbering a row already linked to a
--     different account;
--   * the verified-email guard refuses to overwrite an address the player has
--     already verified under a different email — so a link invite accepted
--     after the player self-verifies a different address can't silently
--     replace (and re-mark verified) their real email.
UPDATE project_players
SET email = sqlc.arg(email),
    password_reset_code_hash = NULL,
    email_verified_at = now(),
    player_account_id = sqlc.arg(player_account_id),
    unlinked_at = NULL
WHERE id = sqlc.arg(id)
  AND deleted_at IS NULL
  AND (player_account_id IS NULL OR player_account_id = sqlc.arg(player_account_id))
  AND (email_verified_at IS NULL OR email = sqlc.arg(email));

-- name: PlayerLinkTargetExists :one
-- Tenant-scoped existence probe used by the link-player accept path to tell a
-- vanished/soft-deleted target row (the invite is dead) apart from a genuine
-- conflict when BindPlayerLinkedEmail affects 0 rows.
SELECT EXISTS (
    SELECT 1 FROM project_players
    WHERE id = sqlc.arg(id)
      AND deleted_at IS NULL
) AS row_exists;

-- name: GetPlayerForAccountLink :one
-- Tenant-scoped: finds an existing (possibly unlinked) player by project +
-- proven email so a public-join / invite can link it instead of creating a
-- duplicate.
SELECT id, player_account_id
FROM project_players
WHERE project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND email_verified_at IS NOT NULL
  AND deleted_at IS NULL;

-- name: CreateLinkedPlayer :one
-- Tenant-scoped: creates a verified player already linked to a global
-- account (public-join / invite-accept). The account's email ownership is
-- already proven, so email_verified_at is set.
INSERT INTO project_players (
    tenant_id, project_id, external_id, identity_kind, email, email_verified_at, player_account_id
)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id),
    sqlc.arg(external_id),
    'generated',
    sqlc.arg(email),
    now(),
    sqlc.arg(player_account_id)
)
RETURNING id;

-- name: GetPlayerAccountRemoteAddrs :one
SELECT remote_addr_ip_lan, remote_addr_ip_public, remote_addr_dns, remote_addr_iroh
FROM player_accounts
WHERE id = sqlc.arg(id);

-- name: SetPlayerAccountRemoteAddrs :exec
UPDATE player_accounts
SET remote_addr_ip_lan    = sqlc.narg(remote_addr_ip_lan),
    remote_addr_ip_public = sqlc.narg(remote_addr_ip_public),
    remote_addr_dns       = sqlc.narg(remote_addr_dns),
    remote_addr_iroh      = sqlc.narg(remote_addr_iroh),
    updated_at            = now()
WHERE id = sqlc.arg(id);

-- name: SetPlayerAccountDisplayName :exec
-- Player-set display name (PATCH /v1/profile). NULL clears it.
UPDATE player_accounts
SET display_name = sqlc.narg(display_name),
    updated_at   = now()
WHERE id = sqlc.arg(id);

-- name: GetPlayerAccountForProjectRead :one
-- Tenant-scoped: resolve a player (in a project the caller's secret key is
-- pinned to) to its linked account id, for the server-side remote-address
-- read path. NULL account => unlinked player, no address.
SELECT player_account_id
FROM project_players
WHERE id = sqlc.arg(id)
  AND project_id = sqlc.arg(project_id)
  AND deleted_at IS NULL;

-- name: SearchPlayerAccounts :many
-- Platform-admin search by email prefix. Bounded LIMIT keeps the scan cheap.
SELECT
    id,
    email::text AS email,
    display_name,
    email_verified_at,
    disabled_at,
    created_at
FROM player_accounts
WHERE (sqlc.arg(query)::text = '' OR email ILIKE sqlc.arg(query)::text || '%')
ORDER BY created_at DESC
LIMIT sqlc.arg(row_limit)::int;
