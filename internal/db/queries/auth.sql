-- name: CreateAnonymousPlayer :one
INSERT INTO project_players (tenant_id, project_id, external_id)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    $1,
    $2
)
RETURNING id, external_id, created_at;

-- name: UpsertUnverifiedEmailPlayer :one
-- Create a new email player, or refresh an existing UNVERIFIED row for this
-- (tenant, project, email) with the new signup's password and verification
-- challenge. The most recent signup owns the pending credential, and because
-- verification still requires the emailed code (which only the address owner
-- receives), a party who pre-registers someone else's email cannot have their
-- password promoted when the real owner signs up and verifies.
--
-- A VERIFIED row is a real account: the DO UPDATE's WHERE leaves it untouched
-- and returns no row, so a duplicate signup can never overwrite a verified
-- user's password. Only a pending row that signup itself created (external_id
-- 'user_…') is refreshed. A row that /v1/auth/link made pending belongs to an
-- anonymous, Steam or custom-token player that already holds a session;
-- refreshing it would let the victim's verify hand that session a verified
-- account. Such a row is left untouched and returns no row too.
-- external_id is kept on refresh so the player id is stable.
-- The lifetime attempt count and lockout survive (as on resend), so a fresh
-- signup cannot reset the brute-force budget; only the per-code attempts reset.
INSERT INTO project_players (
    tenant_id, project_id, external_id, email, password_hash,
    email_verification_code_hash, email_verification_salt,
    email_verification_expires_at, email_verification_last_sent_at
)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    $1, $2, $3, $4, $5, $6, $7, now()
)
ON CONFLICT (tenant_id, project_id, email) WHERE email IS NOT NULL AND deleted_at IS NULL
DO UPDATE SET
    password_hash                   = EXCLUDED.password_hash,
    email_verification_code_hash    = EXCLUDED.email_verification_code_hash,
    email_verification_salt         = EXCLUDED.email_verification_salt,
    email_verification_expires_at   = EXCLUDED.email_verification_expires_at,
    email_verification_attempts     = 0,
    email_verification_last_sent_at = now()
WHERE project_players.email_verified_at IS NULL
  AND starts_with(project_players.external_id, 'user_')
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
SELECT id, project_id, password_hash, email_verified_at
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND email = $2
  AND deleted_at IS NULL
  AND disabled_at IS NULL
  AND unlinked_at IS NULL;

-- name: GetPlayerVerificationState :one
-- password_hash lets verify check that the caller knows the password the
-- pending row holds, so an emailed code alone cannot promote a password
-- someone else set (pre-registration takeover).
SELECT
    id,
    password_hash,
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
  AND deleted_at IS NULL;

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
-- lockout, mirroring CompletePlayerPasswordReset.
UPDATE project_players
SET email_verified_at                    = now(),
    email_verification_code_hash         = NULL,
    email_verification_salt              = NULL,
    email_verification_expires_at        = NULL,
    email_verification_attempts          = 0,
    email_verification_lifetime_attempts = 0,
    email_verification_locked_until      = NULL
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1;

-- name: ClearPlayerVerificationLock :exec
-- The ClearPlayerPasswordResetLock twin for email verification.
UPDATE project_players
SET email_verification_lifetime_attempts = 0,
    email_verification_locked_until      = NULL
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1;

-- name: GetPlayerByExternalID :one
SELECT id, project_id, email_verified_at
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND external_id = $2
  AND deleted_at IS NULL;


-- name: CreateSession :one
INSERT INTO sessions (tenant_id, project_id, player_id, refresh_hash, expires_at)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    $1, $2, $3, $4
)
RETURNING id, created_at;

-- name: GetSessionByRefreshHash :one
-- Joined to project_players so refresh fails for disabled / deleted accounts
-- even if the refresh token is still otherwise valid. revoked_reason lets the
-- refresh handler tell a replayed *rotated* token (theft) from a logged-out one.
SELECT s.id, s.player_id, s.project_id, s.expires_at, s.revoked_at, s.revoked_reason
FROM sessions s
JOIN project_players u ON u.id = s.player_id
WHERE s.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND s.project_id = sqlc.arg(project_id)
  AND s.refresh_hash = sqlc.arg(refresh_hash)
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
UPDATE sessions
SET revoked_at = now(), revoked_reason = 'reuse_detected'
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND player_id = sqlc.arg(player_id)
  AND revoked_at IS NULL;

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
-- none, minting the verification challenge in the same write. The email IS
-- NULL guard makes 0 rows mean "already has credentials"; the per-project
-- email unique index rejects an address another player uses.
UPDATE project_players
SET email = sqlc.arg(email),
    password_hash = sqlc.arg(password_hash),
    email_verification_code_hash = sqlc.arg(email_verification_code_hash),
    email_verification_salt = sqlc.arg(email_verification_salt),
    email_verification_expires_at = sqlc.arg(email_verification_expires_at),
    email_verification_last_sent_at = now()
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND email IS NULL;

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
-- caller takes a player slot.
RETURNING id, (xmax = 0) AS inserted;

-- name: GetPlayerPasswordResetState :one
-- Reset-request/confirm state read, keyed like login. Filters mirror
-- GetPlayerByEmail: disabled/unlinked players read as unknown.
SELECT id, password_hash, password_reset_code_hash, password_reset_salt,
       password_reset_expires_at, password_reset_attempts,
       password_reset_lifetime_attempts, password_reset_locked_until,
       password_reset_last_sent_at
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND deleted_at IS NULL AND disabled_at IS NULL AND unlinked_at IS NULL;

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
-- Change-password / self-disable state read for the authenticated caller.
SELECT id, password_hash, email, disabled_at
FROM project_players
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL;

-- name: UpdatePlayerPassword :exec
UPDATE project_players
SET password_hash = sqlc.arg(password_hash)
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL;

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
