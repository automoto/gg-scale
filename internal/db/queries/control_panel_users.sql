-- name: CountControlPanelUsers :one
SELECT count(*)::bigint FROM control_panel_users;

-- name: LockFirstControlPanelAdmin :exec
-- Transaction-scoped advisory lock that serializes first-run setup. Take it
-- before CreateFirstControlPanelAdmin in the same transaction: under READ
-- COMMITTED its NOT EXISTS does not see the row of a setup that has not
-- committed yet. Released on commit/rollback.
SELECT pg_advisory_xact_lock(hashtextextended('control_panel_first_admin', 0));

-- name: CreateFirstControlPanelAdmin :one
INSERT INTO control_panel_users (email, password_hash, is_platform_admin)
SELECT sqlc.arg(email), sqlc.arg(password_hash), true
WHERE NOT EXISTS (SELECT 1 FROM control_panel_users)
RETURNING id, email::text AS email, is_platform_admin, created_at;

-- name: GetControlPanelUserByEmail :one
-- Disabled accounts (disabled_at IS NOT NULL) are filtered out here so
-- /v1/control-panel/login behaves identically to an unknown email — same
-- dummy bcrypt + invalid_credentials response.
SELECT
    id,
    email::text AS email,
    password_hash,
    is_platform_admin,
    login_failures,
    locked_until,
    last_login_at,
    email_verified_at,
    session_epoch,
    created_at
FROM control_panel_users
WHERE email = sqlc.arg(email)
  AND disabled_at IS NULL;

-- name: GetControlPanelUserAnyStatusByEmail :one
-- Status-blind variant used ONLY by the invite-accept code path so we
-- can distinguish "no row" (truly new email — create user) from "row
-- exists but disabled" (refuse with errInviteForDisabledAccount).
-- DO NOT use this for authentication.
SELECT
    id,
    email::text AS email,
    password_hash,
    is_platform_admin,
    session_epoch,
    disabled_at
FROM control_panel_users
WHERE email = sqlc.arg(email);

-- name: GetControlPanelUserVerificationState :one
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
FROM control_panel_users
WHERE id = sqlc.arg(id)
FOR NO KEY UPDATE;

-- name: LockControlPanelUserVerification :exec
-- Set the lockout window on an account that just tipped over
-- MaxLifetimeAttempts. The Go side computes the timestamp so the lockout
-- duration stays a single source of truth.
UPDATE control_panel_users
SET email_verification_locked_until = sqlc.arg(locked_until)::timestamptz
WHERE id = sqlc.arg(id);

-- name: ClearControlPanelUserVerificationLock :exec
-- The ClearPlayerVerificationLock twin for control panel users.
UPDATE control_panel_users
SET email_verification_lifetime_attempts = 0,
    email_verification_locked_until      = NULL
WHERE id = sqlc.arg(id);

-- name: SetControlPanelUserVerificationCode :exec
UPDATE control_panel_users
SET email_verification_code_hash    = sqlc.arg(code_hash),
    email_verification_salt         = sqlc.arg(code_salt),
    email_verification_expires_at   = sqlc.arg(expires_at),
    email_verification_attempts     = 0,
    email_verification_last_sent_at = now()
WHERE id = sqlc.arg(id);

-- name: RestoreControlPanelUserVerificationCode :exec
-- Undo a code reservation only when it is still the code whose delivery
-- failed. A concurrent request that installed a newer code must win.
UPDATE control_panel_users
SET email_verification_code_hash    = sqlc.narg(previous_code_hash)::bytea,
    email_verification_salt         = sqlc.narg(previous_code_salt)::bytea,
    email_verification_expires_at   = sqlc.narg(previous_expires_at)::timestamptz,
    email_verification_attempts     = sqlc.arg(previous_attempts),
    email_verification_last_sent_at = sqlc.narg(previous_last_sent_at)::timestamptz
WHERE id = sqlc.arg(id)
  AND email_verification_code_hash = sqlc.arg(expected_code_hash)::bytea;

-- name: ReserveControlPanelVerifyAttempt :one
-- Atomic check-and-bump used in place of the previous fetch-then-increment
-- pattern: two parallel wrong codes used to both pass the cap check before
-- either incremented, so the lockout could be overshot. The WHERE clause
-- now folds the bound into the same statement that mutates the counter.
-- Returns 0 rows when already at cap (caller treats as errVerifyLocked).
UPDATE control_panel_users
SET email_verification_attempts = email_verification_attempts + 1,
    email_verification_lifetime_attempts = email_verification_lifetime_attempts + 1
WHERE id = sqlc.arg(id)
  AND email_verification_attempts < sqlc.arg(max_attempts)::int
RETURNING email_verification_attempts, email_verification_lifetime_attempts;

-- name: MarkControlPanelUserVerified :exec
UPDATE control_panel_users
SET email_verified_at               = now(),
    email_verification_code_hash    = NULL,
    email_verification_salt         = NULL,
    email_verification_expires_at   = NULL,
    email_verification_attempts     = 0
WHERE id = sqlc.arg(id);

-- name: GetControlPanelUserByID :one
SELECT
    id,
    email::text AS email,
    is_platform_admin,
    created_at
FROM control_panel_users
WHERE id = sqlc.arg(id);

-- name: IsActivePlatformAdmin :one
-- A fresh read for a platform admin action, in the transaction of the action:
-- the user is a platform admin and is not disabled.
SELECT EXISTS (
    SELECT 1 FROM control_panel_users
    WHERE id = sqlc.arg(id)
      AND is_platform_admin
      AND disabled_at IS NULL
)::boolean AS active;

-- name: RecordControlPanelLoginSuccess :exec
UPDATE control_panel_users
SET login_failures = 0,
    locked_until = NULL,
    last_login_at = now()
WHERE id = sqlc.arg(id);

-- name: BumpControlPanelLoginFailure :one
-- Atomic increment + conditional lockout. The previous read-then-write
-- pattern was TOCTOU-racy: N parallel failed logins all read the same value
-- and wrote N+1, so 10 simultaneous wrong passwords landed at login_failures=1
-- and the lockout never fired. UPDATE...RETURNING serialises under the row
-- lock pgx already takes.
-- A lock that has ended starts the count again. The WHERE lets only an ended
-- lock through, so a lock that is set here is an ended one.
UPDATE control_panel_users
SET login_failures = CASE WHEN locked_until IS NULL THEN login_failures ELSE 0 END + 1,
    locked_until = CASE
        WHEN CASE WHEN locked_until IS NULL THEN login_failures ELSE 0 END + 1 >= sqlc.arg(failure_limit)::int
            THEN sqlc.arg(lockout_until)::timestamptz
    END
WHERE id = sqlc.arg(id)
  -- No row while locked: the attempt is reserved before the password
  -- compare, so requests in flight when the lock is set get no guess.
  AND (locked_until IS NULL OR locked_until <= sqlc.arg(now)::timestamptz)
RETURNING login_failures, locked_until;

-- name: CreateControlPanelPasswordReset :exec
INSERT INTO control_panel_password_resets (control_panel_user_id, token_hash, expires_at)
VALUES (sqlc.arg(control_panel_user_id), sqlc.arg(token_hash), sqlc.arg(expires_at));

-- name: PeekControlPanelPasswordReset :one
-- Read-only validity probe for the GET form page; ConsumeControlPanelPasswordReset
-- is the single-use gate on the actual POST.
SELECT control_panel_user_id
FROM control_panel_password_resets
WHERE token_hash = sqlc.arg(token_hash)
  AND used_at IS NULL
  AND expires_at > now();

-- name: ConsumeControlPanelPasswordReset :one
-- Atomic single-use consume: 0 rows means unknown, expired, or already used.
UPDATE control_panel_password_resets
SET used_at = now()
WHERE token_hash = sqlc.arg(token_hash)
  AND used_at IS NULL
  AND expires_at > now()
RETURNING control_panel_user_id;

-- name: InvalidateControlPanelPasswordResets :exec
-- Burns every outstanding reset link for the user. Run in the same
-- transaction as any password change so an older emailed link cannot reset
-- the password again afterwards.
UPDATE control_panel_password_resets
SET used_at = now()
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND used_at IS NULL;

-- name: DeleteExpiredControlPanelPasswordResets :execrows
-- Retention sweep (password_reset_gc): rows are inert once expired — every
-- lookup filters expires_at — so deleting them a day later is pure hygiene.
DELETE FROM control_panel_password_resets
WHERE expires_at < now() - interval '1 day';

-- name: UpdateControlPanelPassword :exec
-- The epoch bump stops a sign-in that compared the old password and has no
-- session yet. Run it before the statement that revokes the sessions.
UPDATE control_panel_users
SET password_hash = sqlc.arg(password_hash),
    session_epoch = session_epoch + 1,
    login_failures = 0,
    locked_until = NULL
WHERE id = sqlc.arg(id);

-- name: ChangeControlPanelPassword :execrows
-- The change-password twin of UpdateControlPanelPassword. 0 rows: the password
-- is not the one the caller compared (a reset committed after it).
UPDATE control_panel_users
SET password_hash = sqlc.arg(password_hash),
    session_epoch = session_epoch + 1,
    login_failures = 0,
    locked_until = NULL
WHERE id = sqlc.arg(id)
  AND password_hash = sqlc.arg(compared_hash)::bytea;

-- name: BumpControlPanelSessionEpoch :execrows
-- The start of two-factor sign-in: a sign-in that read "two-factor is off"
-- gets no session. 0 rows: the password is not the one the caller compared.
UPDATE control_panel_users
SET session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id)
  AND password_hash = sqlc.arg(compared_hash)::bytea;

-- name: EndControlPanelSignIns :exec
-- Stops each sign-in that is not complete, for example after an unlink of the
-- provider that it used.
UPDATE control_panel_users
SET session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id);

-- name: RevokeAllControlPanelSessionsForUser :exec
UPDATE control_panel_sessions
SET revoked_at = now()
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND revoked_at IS NULL;

-- name: CreateControlPanelSession :one
-- No row: the access of the user ended after the sign-in read session_epoch.
-- FOR SHARE makes an epoch bump and this insert run one after the other. A
-- bump that waits for this insert then revokes the new session.
-- No CSRF secret is stored: the token is computed from the session row.
INSERT INTO control_panel_sessions (
    control_panel_user_id, refresh_hash, expires_at, ip, user_agent
)
SELECT
    u.id,
    sqlc.arg(refresh_hash)::bytea,
    sqlc.arg(expires_at)::timestamptz,
    sqlc.narg(ip)::text,
    sqlc.narg(user_agent)::text
FROM control_panel_users u
WHERE u.id = sqlc.arg(control_panel_user_id)
  AND u.session_epoch = sqlc.arg(session_epoch)
  AND u.disabled_at IS NULL
FOR SHARE
RETURNING id, expires_at, created_at;

-- name: GetControlPanelSessionByRefreshHash :one
-- Joined to control_panel_users so the session dies as soon as a platform
-- admin sets disabled_at, without needing a separate session-purge step
-- on every request path. requireSession maps ErrNoRows to a redirect to
-- /login, which is what we want for disabled accounts.
SELECT
    s.id,
    s.control_panel_user_id,
    s.expires_at,
    s.revoked_at,
    s.created_at,
    u.email::text AS email,
    u.is_platform_admin,
    (u.password_hash IS NOT NULL)::boolean AS has_password
FROM control_panel_sessions s
JOIN control_panel_users u ON u.id = s.control_panel_user_id
WHERE s.refresh_hash = sqlc.arg(refresh_hash)
  AND u.disabled_at IS NULL;

-- name: TouchControlPanelSession :exec
UPDATE control_panel_sessions
SET last_seen_at = now(),
    expires_at = LEAST(sqlc.arg(expires_at)::timestamptz, created_at + interval '7 days')
WHERE id = sqlc.arg(id)
  AND revoked_at IS NULL;

-- name: RevokeControlPanelSession :exec
UPDATE control_panel_sessions
SET revoked_at = now()
WHERE id = sqlc.arg(id)
  AND revoked_at IS NULL;

-- name: ListControlPanelTenantsForUser :many
SELECT
    t.id,
    t.name,
    m.role,
    t.created_at
FROM control_panel_memberships m
JOIN tenants t ON t.id = m.tenant_id
WHERE m.control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND t.deleted_at IS NULL
ORDER BY t.id DESC;

-- name: ListControlPanelTenantsForPlatformAdmin :many
SELECT
    t.id,
    t.name,
    'owner'::text AS role,
    t.created_at
FROM tenants t
WHERE t.deleted_at IS NULL
ORDER BY t.id DESC;

-- name: GetControlPanelMembership :one
SELECT id, role
FROM control_panel_memberships
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND tenant_id = sqlc.arg(tenant_id);

-- name: CreateVerifiedControlPanelUser :one
-- Used by invite acceptance: creates a new user who is verified by
-- definition (they had to click the invite link in their inbox).
INSERT INTO control_panel_users (
    email, password_hash, is_platform_admin, email_verified_at
)
VALUES (
    sqlc.arg(email),
    sqlc.arg(password_hash),
    sqlc.arg(is_platform_admin),
    now()
)
RETURNING id, email::text AS email, is_platform_admin, created_at;

-- name: ListControlPanelUsersForPlatformAdmin :many
-- Powers the /v1/control-panel/admin/users page. tenant_count is a
-- correlated subquery so users with zero memberships still appear.
SELECT
    u.id,
    u.email::text AS email,
    u.is_platform_admin,
    u.disabled_at,
    u.last_login_at,
    u.created_at,
    (SELECT COUNT(*)::bigint FROM control_panel_memberships m WHERE m.control_panel_user_id = u.id) AS tenant_count
FROM control_panel_users u
WHERE (sqlc.narg(email_filter)::text IS NULL OR u.email::text ILIKE '%' || sqlc.narg(email_filter)::text || '%')
ORDER BY u.created_at DESC, u.id DESC
LIMIT sqlc.arg(lim) OFFSET sqlc.arg(off);

-- name: CountEnabledPlatformAdmins :one
SELECT COUNT(*)::bigint
FROM control_panel_users
WHERE is_platform_admin = true
  AND disabled_at IS NULL;

-- name: LockEnabledPlatformAdmins :many
-- Serializes last-admin checks by locking the currently enabled platform
-- admin rows before counting them in the surrounding transaction.
SELECT id
FROM control_panel_users
WHERE is_platform_admin = true
  AND disabled_at IS NULL
ORDER BY id
FOR UPDATE;

-- name: SetControlPanelUserDisabled :exec
-- Nullable timestamptz so the same query handles disable (now()) and
-- enable (NULL). Each one raises the epoch, so a sign-in from before the
-- disable gets no session after the enable.
UPDATE control_panel_users
SET disabled_at = sqlc.narg(disabled_at)::timestamptz,
    session_epoch = session_epoch + 1
WHERE id = sqlc.arg(id);

-- name: RevokeOpenTenantInvitationsByInviter :exec
-- The open invitations to one tenant that a removed member made.
UPDATE control_panel_invitations
SET revoked_at = now()
WHERE invited_by_user_id = sqlc.arg(invited_by_user_id)
  AND tenant_id = sqlc.arg(tenant_id)::bigint
  AND accepted_at IS NULL
  AND revoked_at IS NULL;

-- name: RevokeOpenInvitationsByInviter :exec
-- Bulk-revoke the outgoing invitations a (now-disabled) user created.
-- Re-enabling does NOT un-revoke these; the platform admin can re-issue.
UPDATE control_panel_invitations
SET revoked_at = now()
WHERE invited_by_user_id = sqlc.arg(invited_by_user_id)
  AND accepted_at IS NULL
  AND revoked_at IS NULL;

-- name: LockControlPanelUser :exec
-- Holds the user row until the transaction ends, so a disable or a password
-- reset waits for the write or stops it. NO KEY UPDATE, not SHARE: two writes
-- of one user that both change the row would deadlock on a shared lock.
SELECT id
FROM control_panel_users
WHERE id = sqlc.arg(id)
FOR NO KEY UPDATE;

-- name: IsLiveControlPanelSession :one
-- Checks that the session and its user can still act. Call it after
-- LockControlPanelUser as its own statement: a statement that waits for the
-- user row reads the session row from before the wait.
SELECT EXISTS (
SELECT 1
FROM control_panel_users u
JOIN control_panel_sessions s ON s.control_panel_user_id = u.id
WHERE s.id = sqlc.arg(session_id)
  AND s.revoked_at IS NULL
  AND u.disabled_at IS NULL
  AND u.is_platform_admin = sqlc.arg(is_platform_admin)
);

-- name: LockControlPanelMembership :one
-- Reads the role of the user in the team of the tenant, and stops a remove or
-- a change of the role until the transaction ends.
SELECT role
FROM control_panel_memberships
WHERE control_panel_user_id = sqlc.arg(user_id)
  AND tenant_id = sqlc.arg(tenant_id)
FOR SHARE;
