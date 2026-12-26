-- name: CreateAnonymousPlayer :one
INSERT INTO project_players (tenant_id, project_id, external_id, identity_kind)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    $1,
    $2,
    'generated'
)
RETURNING id, external_id, created_at, session_generation;

-- name: CreateVerifiedEmailPlayer :one
-- POST /v1/auth/verify with no session: the code proved the address, so the
-- new player has it as a proven email. The per-project email unique index
-- refuses an address that a player has.
INSERT INTO project_players (tenant_id, project_id, external_id, identity_kind, email, password_hash, email_verified_at)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id), sqlc.arg(external_id), 'generated', sqlc.arg(email),
    sqlc.arg(password_hash), now()
)
RETURNING id;

-- name: GetPlayerByEmail :one
-- Disabled accounts (disabled_at IS NOT NULL) are filtered out here so
-- /v1/auth/login behaves identically to an unknown email — same dummy
-- bcrypt + invalid_credentials response. Same for players who unlinked
-- themselves from the project (unlinked_at): blocked until re-invited.
-- session_epoch comes from the same read as the lifecycle filter: a disable
-- that commits later bumps the epoch, so the token minted here is then stale.
-- session_generation does the same for the session: see CreateSession.
-- An email that is not verified is from a release that stored pending
-- addresses on the row. It counts as no email, here and in each lookup by
-- email.
SELECT id, project_id, password_hash, session_epoch, session_generation
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND email = $2
  AND email_verified_at IS NOT NULL
  AND deleted_at IS NULL
  AND disabled_at IS NULL
  AND unlinked_at IS NULL;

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
-- refresh and logout handlers tell a rotated token that comes back (theft)
-- from a logged-out one.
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
-- Logout path. The project is the one of the API key, so the key of one game
-- cannot end a session of another game. It has no player filter: a disabled
-- player can still end its session. A later replay of this hash is a stale
-- retry of the client, not reuse, so it does not end the other sessions.
UPDATE sessions
SET revoked_at = now(), revoked_reason = 'logout'
WHERE project_id = sqlc.arg(project_id)
  AND refresh_hash = sqlc.arg(refresh_hash)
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

-- name: LinkPlayerProvenEmail :execrows
-- POST /v1/auth/verify with the session of a player that has no password:
-- the proven email and this password become its sign-in. 0 rows means the
-- player has an owner already: an email, a password or an account. A session
-- alone must not set credentials there. The guard is in the write, because
-- the caller's read took no lock. An unverified email counts as no email.
-- external_id is the identity that the caller checked (and, for Steam or a
-- custom token, saw proven again): a Steam link after that check stops the
-- write. session_epoch is the one of the session: a ban or a disable after
-- the session check stops the write too.
UPDATE project_players
SET email = sqlc.arg(email),
    email_verified_at = now(),
    password_hash = sqlc.arg(password_hash),
    password_reset_code_hash = NULL
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND external_id = sqlc.arg(external_id)
  AND session_epoch = sqlc.arg(session_epoch)::bigint
  AND (email IS NULL OR email_verified_at IS NULL)
  AND password_hash IS NULL
  AND player_account_id IS NULL;

-- name: ChangePlayerProvenEmail :execrows
-- POST /v1/auth/verify with the session of a player that has a password: the
-- proven email replaces the one it has. 0 rows: the password is not the one
-- the caller compared, or the session ended (session_epoch): a banned player
-- must not leave the banned address during its last request. A reset code was mailed to the old address, so it must
-- not count for the new one.
UPDATE project_players
SET email = sqlc.arg(email),
    email_verified_at = now(),
    password_reset_code_hash = NULL
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND session_epoch = sqlc.arg(session_epoch)::bigint
  AND password_hash = sqlc.arg(compared_hash)::bytea;

-- name: ClearUnverifiedPlayerEmail :execrows
-- Rollout only: the previous release stores a pending address on the player
-- row, and the email unique index counts it. Before a proven email is
-- written, the same address leaves the rows that did not prove it. The
-- password stays (see LinkPlayerProvenEmail). Remove this query when no
-- supported release writes an unverified email.
UPDATE project_players
SET email = NULL
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND email_verified_at IS NULL
  AND deleted_at IS NULL;

-- name: ReplacePlayerExternalID :execrows
-- Steam linking: swap a generated identity for the platform identity.
-- Compare-and-swap on the old value so a concurrent change loses cleanly;
-- the per-project external_id unique index rejects an identity another
-- player already holds. The owner guard is in the write, because the call to
-- Valve sits between the caller's check and this statement: the password is
-- the one the caller compared, and a player with no password has no proven
-- email and no account.
UPDATE project_players
SET external_id = sqlc.arg(new_external_id),
    identity_kind = 'steam'
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND external_id = sqlc.arg(old_external_id)
  AND password_hash IS NOT DISTINCT FROM sqlc.narg(password_hash)
  AND (password_hash IS NOT NULL
       OR ((email IS NULL OR email_verified_at IS NULL) AND player_account_id IS NULL));

-- name: GetTenantCustomTokenPublicKey :one
SELECT custom_token_public_key
FROM tenants
WHERE id = current_setting('app.tenant_id', true)::bigint;

-- name: UpsertPlayerByExternalID :one
-- Steam and custom-token sign-in: find existing player with this external_id
-- under (tenant, project) or create one. Idempotent across repeated calls.
-- identity_kind is set only on a new row.
INSERT INTO project_players (tenant_id, project_id, external_id, identity_kind)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id), sqlc.arg(external_id), sqlc.arg(identity_kind)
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
-- GetPlayerByEmail: proven emails only, and disabled/unlinked players read as
-- unknown.
-- Row lock: it keeps the email fixed until the caller commits, so a code is
-- never stored for an address it was not mailed to. NO KEY: it blocks every
-- UPDATE of the row but not the foreign-key lock of a session insert, which
-- would deadlock a refresh with reset confirm.
-- external_id and identity_kind tell a player that an invite made (kind
-- generated, a user_ id) from one that another credential opens; the kind
-- is read as GetPlayerAuthCredentials reads it.
SELECT id, password_hash, password_reset_code_hash, password_reset_salt,
       password_reset_expires_at, password_reset_attempts,
       password_reset_lifetime_attempts, password_reset_locked_until,
       password_reset_last_sent_at, external_id,
       (CASE WHEN identity_kind IS NULL OR (external_id LIKE 'steam:%' AND identity_kind <> 'steam')
             THEN player_identity_kind_from_history(tenant_id, id, external_id)
             ELSE identity_kind
        END)::text AS identity_kind
FROM project_players
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND email_verified_at IS NOT NULL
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
-- Change-password / self-disable / link / verify state read for the
-- authenticated caller, and the kind check of Steam and custom-token sign-in.
-- has_email: a proven email. identity_kind: the kind of credential that opens
-- the player (see migrations 0067 and 0069). The history decides for a row
-- from before the column, and for a steam: id with a stored kind that is not
-- steam: a Steam link by the previous release set the id and not the kind.
SELECT id, external_id, password_hash, disabled_at,
       (CASE WHEN identity_kind IS NULL OR (external_id LIKE 'steam:%' AND identity_kind <> 'steam')
             THEN player_identity_kind_from_history(tenant_id, id, external_id)
             ELSE identity_kind
        END)::text AS identity_kind,
       (email IS NOT NULL AND email_verified_at IS NOT NULL)::boolean AS has_email,
       (player_account_id IS NOT NULL)::boolean AS has_account
FROM project_players
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: UpdatePlayerPassword :execrows
-- 0 rows: the password is not the one the caller compared (a reset committed
-- after it). The epoch bump ends every access token of the player, as a
-- password reset does.
UPDATE project_players
SET password_hash = sqlc.arg(password_hash),
    session_epoch = session_epoch + 1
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
  AND email_verified_at IS NOT NULL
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
