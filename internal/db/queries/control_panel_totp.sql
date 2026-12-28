-- name: UpsertControlPanelTOTPPending :one
-- Starts (or restarts) enrollment. The WHERE guard makes this a no-op for a
-- confirmed credential — zero rows means "already enabled", so a stray setup
-- POST can never silently replace a live secret.
INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc)
VALUES (sqlc.arg(control_panel_user_id), sqlc.arg(secret_enc))
ON CONFLICT (control_panel_user_id) DO UPDATE
SET secret_enc = EXCLUDED.secret_enc,
    last_used_step = 0,
    attempts = 0,
    locked_until = NULL,
    created_at = now()
WHERE control_panel_user_totp.confirmed_at IS NULL
RETURNING control_panel_user_id;

-- name: GetControlPanelTOTP :one
SELECT control_panel_user_id, secret_enc, confirmed_at, last_used_step, attempts, locked_until
FROM control_panel_user_totp
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id);

-- name: ConfirmControlPanelTOTP :execrows
-- last_used_step records the enrollment code's timestep so the same code
-- cannot be replayed at the first login challenge. secret_enc is the secret
-- that the caller read and checked the code against: when a later setup
-- replaced it, zero rows match, so only a checked secret is turned on.
UPDATE control_panel_user_totp
SET confirmed_at = now(),
    last_used_step = sqlc.arg(last_used_step),
    attempts = 0,
    locked_until = NULL
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND confirmed_at IS NULL
  AND secret_enc = sqlc.arg(secret_enc);

-- name: DeleteControlPanelTOTP :exec
-- Backup codes cascade with the credential row.
DELETE FROM control_panel_user_totp
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id);

-- name: ReserveControlPanelTOTPAttempt :one
-- Atomic check-and-bump, same shape as ReserveControlPanelVerifyAttempt: the
-- cap lives in the WHERE so parallel wrong codes cannot overshoot it.
-- Returns 0 rows when already at cap (caller treats as locked).
UPDATE control_panel_user_totp
SET attempts = attempts + 1,
    locked_until = CASE
        WHEN attempts + 1 >= sqlc.arg(max_attempts)::int
            THEN sqlc.arg(lockout_until)::timestamptz
        ELSE locked_until
    END
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND attempts < sqlc.arg(max_attempts)::int
RETURNING attempts, locked_until;

-- name: ResetControlPanelTOTPAttempts :exec
UPDATE control_panel_user_totp
SET attempts = 0,
    locked_until = NULL
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id);

-- name: ReleaseControlPanelTOTPAttempt :exec
-- Gives back one reserved attempt: a valid code that was already used is not
-- a guess. When that attempt reached the cap, the lockout that it set goes
-- with it. The attempts of other requests stay counted, so a used code
-- cannot clear the wrong codes that came before it.
UPDATE control_panel_user_totp
SET attempts = GREATEST(attempts - 1, 0),
    locked_until = CASE
        WHEN attempts = sqlc.arg(max_attempts)::int THEN NULL
        ELSE locked_until
    END
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id);

-- name: ClearEndedControlPanelTOTPLock :exec
-- A lock that has ended restarts the attempt budget. The guard in the WHERE
-- lets only one of the requests that read the same ended lock clear it. The
-- others match no row, so they cannot clear the attempts made after it.
UPDATE control_panel_user_totp
SET attempts = 0,
    locked_until = NULL
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND locked_until <= sqlc.arg(now)::timestamptz;

-- name: SetControlPanelTOTPLastUsedStep :execrows
-- The monotonic guard in the WHERE makes replay detection atomic: 0 rows
-- means another request already consumed this timestep.
UPDATE control_panel_user_totp
SET last_used_step = sqlc.arg(last_used_step)::bigint
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND last_used_step < sqlc.arg(last_used_step)::bigint;

-- name: DeleteControlPanelTOTPBackupCodes :exec
DELETE FROM control_panel_user_totp_backup_codes
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id);

-- name: InsertControlPanelTOTPBackupCodes :copyfrom
-- Bulk-inserts a fresh backup-code set in one round-trip (pgx COPY).
INSERT INTO control_panel_user_totp_backup_codes (control_panel_user_id, code_hash)
VALUES ($1, $2);

-- name: ConsumeControlPanelTOTPBackupCode :one
-- Single-use enforced by the used_at IS NULL guard in the same statement
-- that marks it used. 0 rows = unknown or already-spent code.
UPDATE control_panel_user_totp_backup_codes
SET used_at = now()
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND code_hash = sqlc.arg(code_hash)
  AND used_at IS NULL
RETURNING id;

-- name: CountControlPanelTOTPBackupCodesRemaining :one
SELECT COUNT(*)::bigint
FROM control_panel_user_totp_backup_codes
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND used_at IS NULL;

-- name: CreateControlPanelTrustedDevice :execrows
-- 0 rows: the access of the user ended after the sign-in read session_epoch.
-- The guard is the one of CreateControlPanelSession.
INSERT INTO control_panel_trusted_devices (control_panel_user_id, token_hash, expires_at, ip, user_agent)
SELECT
    u.id,
    sqlc.arg(token_hash)::bytea,
    sqlc.arg(expires_at)::timestamptz,
    sqlc.narg(ip)::text,
    sqlc.narg(user_agent)::text
FROM control_panel_users u
WHERE u.id = sqlc.arg(control_panel_user_id)
  AND u.session_epoch = sqlc.arg(session_epoch)
  AND u.disabled_at IS NULL
FOR SHARE;

-- name: GetControlPanelTrustedDevice :one
-- Keyed by user AND token so a token minted for one account can never
-- satisfy another's challenge.
SELECT id
FROM control_panel_trusted_devices
WHERE token_hash = sqlc.arg(token_hash)
  AND control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND expires_at > now();

-- name: DeleteControlPanelTrustedDevicesForUser :exec
DELETE FROM control_panel_trusted_devices
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id);

-- name: DeleteExpiredControlPanelTrustedDevices :execrows
DELETE FROM control_panel_trusted_devices
WHERE expires_at < now();

-- name: RevokeOtherControlPanelSessionsForUser :exec
-- 2FA enable/disable revokes every session except the one doing the change;
-- the RevokeAll variant would log the acting user out mid-flow.
UPDATE control_panel_sessions
SET revoked_at = now()
WHERE control_panel_user_id = sqlc.arg(control_panel_user_id)
  AND id <> sqlc.arg(keep_session_id)
  AND revoked_at IS NULL;
