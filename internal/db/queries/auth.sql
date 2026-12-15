-- name: CreateAnonymousPlayer :one
INSERT INTO project_players (tenant_id, project_id, external_id)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    $1,
    $2
)
RETURNING id, external_id, created_at, session_generation;

-- name: UpsertUnverifiedEmailPlayer :one
-- Create a pending email player, or mint a new code for a pending row that
-- signup itself made, once the cooldown has passed. No row: the address is
-- verified, is pending on a row that has a session (link, profile change), or
-- is inside the cooldown. The password of a pending row is not replaced here;
-- verify sets it (MarkPlayerVerified). player_account_id IS NULL also covers
-- rows from a release that did not keep signup_pending: a verify sets it.
INSERT INTO project_players (
    tenant_id, project_id, external_id, email, password_hash,
    email_verification_code_hash, email_verification_salt,
    email_verification_expires_at, email_verification_last_sent_at,
    signup_pending
)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id), sqlc.arg(external_id), sqlc.arg(email),
    sqlc.arg(password_hash), sqlc.arg(email_verification_code_hash),
    sqlc.arg(email_verification_salt),
    sqlc.arg(email_verification_expires_at), now(), true
)
ON CONFLICT (tenant_id, project_id, email) WHERE email IS NOT NULL AND deleted_at IS NULL
DO UPDATE SET
    email_verification_code_hash    = EXCLUDED.email_verification_code_hash,
    email_verification_salt         = EXCLUDED.email_verification_salt,
    email_verification_expires_at   = EXCLUDED.email_verification_expires_at,
    email_verification_attempts     = 0,
    email_verification_last_sent_at = now()
WHERE project_players.signup_pending
  AND project_players.player_account_id IS NULL
  AND project_players.email_verified_at IS NULL
  AND (project_players.email_verification_last_sent_at IS NULL
       OR project_players.email_verification_last_sent_at <= sqlc.arg(resend_before)::timestamptz)
RETURNING id, (xmax = 0) AS inserted;

-- name: DeleteUndeliveredEmailPlayer :execrows
-- Remove a new email player whose first verification email failed. The code
-- guard keeps a row that a later request changed.
DELETE FROM project_players
WHERE id = sqlc.arg(id)
  AND email_verified_at IS NULL
  AND email_verification_code_hash = sqlc.arg(expected_code_hash)::bytea;

-- name: GetPlayerByEmail :one
-- Disabled accounts (disabled_at IS NOT NULL) are filtered out here so
-- /v1/auth/login behaves identically to an unknown email — same dummy
-- bcrypt + invalid_credentials response. Same for players who unlinked
-- themselves from the project (unlinked_at): blocked until re-invited.
-- session_epoch comes from the same read as the lifecycle filter: a disable
-- that commits later bumps the epoch, so the token minted here is then stale.
-- session_generation does the same for the session: see CreateSession.
SELECT id, project_id, password_hash, email_verified_at, session_epoch, session_generation
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND email = $2
  AND deleted_at IS NULL
  AND disabled_at IS NULL
  AND unlinked_at IS NULL;

-- name: GetPlayerVerificationState :one
-- verify compares password_hash unless signup_pending is set. The row lock
-- keeps the email fixed until the caller commits: the writes that follow are
-- keyed by id, so a parallel email change must not land between them.
-- NO KEY: it blocks every UPDATE of the row but not the foreign-key lock of
-- a session insert, which would deadlock a refresh with reset confirm.
SELECT
    id,
    password_hash,
    (signup_pending AND player_account_id IS NULL)::boolean AS signup_pending,
    email_verified_at,
    email_verification_code_hash,
    email_verification_salt,
    email_verification_expires_at,
    email_verification_attempts,
    email_verification_lifetime_attempts,
    email_verification_locked_until,
    email_verification_last_sent_at
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND email = $2
  AND deleted_at IS NULL
FOR NO KEY UPDATE;

-- name: LockPlayerVerification :exec
UPDATE project_players
SET email_verification_locked_until = sqlc.arg(locked_until)::timestamptz
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id);

-- name: SetPlayerVerificationCode :exec
UPDATE project_players
SET email_verification_code_hash    = $3,
    email_verification_salt         = $4,
    email_verification_expires_at   = $5,
    email_verification_attempts     = 0,
    email_verification_last_sent_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND id = $2;

-- name: ReservePlayerVerifyAttempt :one
-- Atomic check-and-bump (see ReserveControlPanelVerifyAttempt for the
-- TOCTOU explanation). Returns 0 rows when already at cap.
UPDATE project_players
SET email_verification_attempts = email_verification_attempts + 1,
    email_verification_lifetime_attempts = email_verification_lifetime_attempts + 1
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg('id')
  AND email_verification_attempts < sqlc.arg('max_attempts')::int
RETURNING email_verification_attempts, email_verification_lifetime_attempts;

-- name: MarkPlayerVerified :exec
-- A proven verification also restarts the lifetime budget and drops any
-- lockout, mirroring CompletePlayerPasswordReset. password_hash is set for a
-- signup_pending row only: the code is the proof there, so the password sent
-- with it replaces what any earlier signup stored.
UPDATE project_players
SET email_verified_at                    = now(),
    signup_pending                       = false,
    password_hash                        = COALESCE(sqlc.narg(password_hash)::bytea, password_hash),
    email_verification_code_hash         = NULL,
    email_verification_salt              = NULL,
    email_verification_expires_at        = NULL,
    email_verification_attempts          = 0,
    email_verification_lifetime_attempts = 0,
    email_verification_locked_until      = NULL
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id);

-- name: ClearPlayerVerificationLock :exec
-- The ClearPlayerPasswordResetLock twin for email verification.
UPDATE project_players
SET email_verification_lifetime_attempts = 0,
    email_verification_locked_until      = NULL
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1;

-- name: GetPlayerByExternalID :one
-- blocked: the player is disabled or unlinked. The caller refuses the
-- sign-in. A filter here would read as "no player", and the upsert that
-- follows would find the same row again.
SELECT id, project_id, email_verified_at, session_epoch, session_generation,
       (disabled_at IS NOT NULL OR unlinked_at IS NOT NULL)::boolean AS blocked
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND external_id = $2
  AND deleted_at IS NULL;


-- name: CreateSession :one
-- session_generation is the value that the sign-in read with the player, not
-- the current one: a revoke of every session (RevokeActivePlayerSessions)
-- that commits between that read and this insert makes the session dead.
INSERT INTO sessions (tenant_id, project_id, player_id, refresh_hash, expires_at, session_generation)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id), sqlc.arg(player_id), sqlc.arg(refresh_hash),
    sqlc.arg(expires_at), sqlc.arg(session_generation)::int
)
RETURNING id, created_at;

-- name: GetSessionByRefreshHash :one
-- Joined to project_players so refresh fails for disabled / deleted accounts
-- even if the refresh token is still otherwise valid. revoked_reason lets the
-- refresh handler tell a replayed *rotated* token (theft) from a logged-out one.
-- A session from an older generation reads as unknown. NULL is a session from
-- a release that did not store the generation.
SELECT s.id, s.player_id, s.project_id, s.expires_at, s.revoked_at, s.revoked_reason,
       u.session_epoch, u.session_generation
FROM sessions s
JOIN project_players u ON u.id = s.player_id
WHERE s.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND s.project_id = sqlc.arg(project_id)
  AND s.refresh_hash = sqlc.arg(refresh_hash)
  AND (s.session_generation IS NULL OR s.session_generation = u.session_generation)
  AND u.deleted_at IS NULL
  AND u.disabled_at IS NULL
  AND u.unlinked_at IS NULL;

-- name: RevokeSession :execrows
-- Rotation path: the token is being superseded by a freshly-issued one, so a
-- later replay of this hash is a reuse (theft) signal.
UPDATE sessions
SET revoked_at = now(), revoked_reason = 'rotated'
WHERE id = $1
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND revoked_at IS NULL;

-- name: RevokeSessionByRefreshHash :one
-- Logout path: a later replay of this hash is a benign stale-client retry, not
-- reuse, so it must NOT trip the family kill.
UPDATE sessions
SET revoked_at = now(), revoked_reason = 'logout'
WHERE refresh_hash = $1
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND revoked_at IS NULL
RETURNING player_id;

-- name: RevokeActivePlayerSessions :execrows
-- Reuse-detection response: nuke every live session for the player in this
-- project. Paired with BumpPlayerSessionEpoch so outstanding access tokens die
-- at the epoch gate immediately, not just at TTL.
-- The generation bump ends a session that a parallel sign-in or refresh has
-- not committed yet: this UPDATE cannot see that row. The join makes the
-- player row the first lock, the order of the callers that write it first.
WITH bumped AS (
    UPDATE project_players p
    SET session_generation = p.session_generation + 1
    WHERE p.tenant_id = current_setting('app.tenant_id', true)::bigint
      AND p.project_id = sqlc.arg(project_id)
      AND p.id = sqlc.arg(player_id)
    RETURNING p.id
)
UPDATE sessions s
SET revoked_at = now(), revoked_reason = 'reuse_detected'
FROM bumped
WHERE s.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND s.project_id = sqlc.arg(project_id)
  AND s.player_id = bumped.id
  AND s.revoked_at IS NULL;

-- name: ListPlayerSessionEpochs :many
-- Batched lifecycle sweep for live WebSockets: one query per tenant with
-- open sockets per sweep interval (O(tenants), not O(sockets)). A player
-- missing from the result (deleted) reads as revoked.
SELECT id, session_epoch
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = ANY(sqlc.arg(ids)::bigint[])
  AND deleted_at IS NULL;

-- name: LinkPlayerEmailCredentials :execrows
-- POST /v1/auth/link: attach email + password sign-in to a player that has
-- never had any, minting the verification challenge in the same write. 0 rows
-- means the player has an owner already: an email, a password (a row keeps it
-- when DetachUnverifiedPlayerEmail takes its email), or an account. A session
-- alone must not set credentials there; that player sets an email in the
-- profile and verifies it with the password. The per-project email unique
-- index rejects an address another player uses.
UPDATE project_players
SET email = sqlc.arg(email),
    signup_pending = false,
    password_reset_code_hash = NULL,
    password_hash = sqlc.arg(password_hash),
    email_verification_code_hash = sqlc.arg(email_verification_code_hash),
    email_verification_salt = sqlc.arg(email_verification_salt),
    email_verification_expires_at = sqlc.arg(email_verification_expires_at),
    email_verification_last_sent_at = now()
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND email IS NULL
  AND password_hash IS NULL
  AND player_account_id IS NULL;

-- name: ReplacePlayerExternalID :execrows
-- Steam linking: swap a generated identity for the platform identity.
-- Compare-and-swap on the old value so a concurrent change loses cleanly;
-- the per-project external_id unique index rejects an identity another
-- player already holds.
UPDATE project_players
SET external_id = sqlc.arg(new_external_id)
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND external_id = sqlc.arg(old_external_id);

-- name: GetTenantCustomTokenPublicKey :one
SELECT custom_token_public_key
FROM tenants
WHERE id = current_setting('app.tenant_id', true)::bigint;

-- name: UpsertPlayerByExternalID :one
-- Custom-token flow: find existing player with this external_id under
-- (tenant, project) or create one. Idempotent across repeated calls.
INSERT INTO project_players (tenant_id, project_id, external_id)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    $1, $2
)
ON CONFLICT (tenant_id, project_id, external_id)
    WHERE deleted_at IS NULL
DO UPDATE SET external_id = EXCLUDED.external_id
-- inserted is false when a parallel sign-in made the row first, so only one
-- caller takes a player slot. That row can be disabled or unlinked by now, so
-- the lifecycle state and the epoch come back from this same statement.
RETURNING id, (xmax = 0) AS inserted, session_epoch, session_generation,
          (disabled_at IS NOT NULL OR unlinked_at IS NOT NULL)::boolean AS blocked;

-- name: GetPlayerPasswordResetState :one
-- Reset-request/confirm state read, keyed like login. Filters mirror
-- GetPlayerByEmail: disabled/unlinked players read as unknown, verified or
-- not, so a reset cannot give a disabled or unlinked person a new player. An
-- unverified row is included: the reset code proves the address, and confirm
-- then gives the address to its owner (claimProvenEmail) and never sets a
-- password on a row that another player's session holds.
-- Row lock: as in GetPlayerVerificationState, so a code is never stored for
-- an address it was not mailed to.
SELECT id, password_hash, password_reset_code_hash, password_reset_salt,
       password_reset_expires_at, password_reset_attempts,
       password_reset_lifetime_attempts, password_reset_locked_until,
       password_reset_last_sent_at,
       (email_verified_at IS NOT NULL)::boolean AS email_verified,
       (signup_pending AND player_account_id IS NULL)::boolean AS signup_pending
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND deleted_at IS NULL AND disabled_at IS NULL AND unlinked_at IS NULL
FOR NO KEY UPDATE;

-- name: SetPlayerPasswordResetChallenge :exec
-- Mints a fresh reset code: per-code attempts restart, lifetime attempts and
-- the lockout survive so re-requesting codes never grants extra guesses.
UPDATE project_players
SET password_reset_code_hash    = sqlc.arg(code_hash),
    password_reset_salt         = sqlc.arg(salt),
    password_reset_expires_at   = sqlc.arg(expires_at),
    password_reset_attempts     = 0,
    password_reset_last_sent_at = now()
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL;

-- name: ReservePlayerPasswordResetAttempt :one
-- Atomic check-and-bump, the ReservePlayerVerifyAttempt twin for resets.
UPDATE project_players
SET password_reset_attempts          = password_reset_attempts + 1,
    password_reset_lifetime_attempts = password_reset_lifetime_attempts + 1
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND password_reset_attempts < sqlc.arg(max_attempts)
RETURNING password_reset_attempts, password_reset_lifetime_attempts;

-- name: LockPlayerPasswordReset :exec
UPDATE project_players
SET password_reset_locked_until = sqlc.arg(locked_until)
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: CompletePlayerPasswordReset :execrows
-- Sets the new password, clears the challenge, and bumps the session epoch so
-- every outstanding access token (possibly an attacker's) dies immediately.
-- A proven reset also restarts the lifetime budget and drops any lockout:
-- the caller just demonstrated control of the inbox. The code_hash condition
-- pins completion to the exact challenge the caller validated — 0 rows means
-- a concurrent re-request replaced it and the code no longer counts.
UPDATE project_players
SET password_hash                    = sqlc.arg(password_hash),
    password_reset_code_hash         = NULL,
    password_reset_salt              = NULL,
    password_reset_expires_at        = NULL,
    password_reset_attempts          = 0,
    password_reset_lifetime_attempts = 0,
    password_reset_locked_until      = NULL,
    session_epoch                    = session_epoch + 1
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND password_reset_code_hash = sqlc.arg(code_hash)
  AND deleted_at IS NULL;

-- name: ClearPlayerPasswordResetLock :exec
-- Runs when a confirm attempt arrives after the lockout expired: the lockout
-- window is over, so the lifetime budget restarts with it.
UPDATE project_players
SET password_reset_lifetime_attempts = 0,
    password_reset_locked_until      = NULL
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint;

-- name: GetPlayerAuthCredentials :one
-- Change-password / self-disable / link state read for the authenticated
-- caller.
SELECT id, password_hash, email, disabled_at,
       (player_account_id IS NOT NULL)::boolean AS has_account
FROM project_players
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL;

-- name: UpdatePlayerPassword :execrows
-- 0 rows: the password is not the one the caller compared (a reset committed
-- after it).
UPDATE project_players
SET password_hash = sqlc.arg(password_hash)
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND password_hash = sqlc.arg(compared_hash)::bytea;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: SetPlayerDisabledSelf :execrows
-- Self-service disable: the epoch bump revokes live access tokens through the
-- middleware gate. 0 rows = already disabled or gone.
UPDATE project_players
SET disabled_at   = now(),
    session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND disabled_at IS NULL;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: RequestPlayerDeleteSelf :one
-- Self-service delete request: disables the player (keeping an earlier
-- suspension timestamp intact) and stamps delete_requested_at with the same
-- now() so cancel can tell the two apart. The purge sweep hard-deletes the
-- row once the grace window passes. 0 rows = gone or already pending.
UPDATE project_players
SET delete_requested_at = now(),
    disabled_at   = COALESCE(disabled_at, now()),
    session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND delete_requested_at IS NULL
RETURNING delete_requested_at;

-- name: GetPlayerPendingDeleteByEmail :one
-- Credential lookup for the pre-session delete-cancel endpoint: the request
-- revoked every session and login filters disabled players, so cancel
-- re-authenticates with email + password against the pending row directly.
SELECT id, project_id, password_hash, delete_requested_at, delete_requested_by_admin
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND email = $2
  AND deleted_at IS NULL
  AND delete_requested_at IS NOT NULL;

-- name: CancelPlayerDeleteSelf :execrows
-- Clears the pending request; lifts the disable only when the request created
-- it (disabled_at = delete_requested_at), so a suspension that predates the
-- request survives the cancel. An admin's request is not the player's to
-- cancel. 0 rows = no pending player request (or purged).
UPDATE project_players
SET disabled_at = CASE WHEN disabled_at = delete_requested_at THEN NULL ELSE disabled_at END,
    delete_requested_at = NULL
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND delete_requested_at IS NOT NULL
  AND NOT delete_requested_by_admin;
