-- Player-account mirrors of control_panel_totp.sql; see the comments there for
-- the atomicity rationale on each statement.

-- name: UpsertPlayerAccountTOTPPending :one
INSERT INTO player_account_totp (player_account_id, secret_enc)
VALUES (sqlc.arg(player_account_id), sqlc.arg(secret_enc))
ON CONFLICT (player_account_id) DO UPDATE
SET secret_enc = EXCLUDED.secret_enc,
    last_used_step = 0,
    attempts = 0,
    locked_until = NULL,
    created_at = now()
WHERE player_account_totp.confirmed_at IS NULL
RETURNING player_account_id;

-- name: GetPlayerAccountTOTP :one
SELECT player_account_id, secret_enc, confirmed_at, last_used_step, attempts, locked_until
FROM player_account_totp
WHERE player_account_id = sqlc.arg(player_account_id);

-- name: ConfirmPlayerAccountTOTP :execrows
UPDATE player_account_totp
SET confirmed_at = now(),
    last_used_step = sqlc.arg(last_used_step),
    attempts = 0,
    locked_until = NULL
WHERE player_account_id = sqlc.arg(player_account_id)
  AND confirmed_at IS NULL
  AND secret_enc = sqlc.arg(secret_enc);

-- name: DeletePlayerAccountTOTP :exec
DELETE FROM player_account_totp
WHERE player_account_id = sqlc.arg(player_account_id);

-- name: ReservePlayerAccountTOTPAttempt :one
UPDATE player_account_totp
SET attempts = attempts + 1,
    locked_until = CASE
        WHEN attempts + 1 >= sqlc.arg(max_attempts)::int
            THEN sqlc.arg(lockout_until)::timestamptz
        ELSE locked_until
    END
WHERE player_account_id = sqlc.arg(player_account_id)
  AND attempts < sqlc.arg(max_attempts)::int
RETURNING attempts, locked_until;

-- name: ResetPlayerAccountTOTPAttempts :exec
UPDATE player_account_totp
SET attempts = 0,
    locked_until = NULL
WHERE player_account_id = sqlc.arg(player_account_id);

-- name: ReleasePlayerAccountTOTPAttempt :exec
UPDATE player_account_totp
SET attempts = GREATEST(attempts - 1, 0),
    locked_until = CASE
        WHEN attempts = sqlc.arg(max_attempts)::int THEN NULL
        ELSE locked_until
    END
WHERE player_account_id = sqlc.arg(player_account_id);

-- name: ClearEndedPlayerAccountTOTPLock :exec
UPDATE player_account_totp
SET attempts = 0,
    locked_until = NULL
WHERE player_account_id = sqlc.arg(player_account_id)
  AND locked_until <= sqlc.arg(now)::timestamptz;

-- name: SetPlayerAccountTOTPLastUsedStep :execrows
UPDATE player_account_totp
SET last_used_step = sqlc.arg(last_used_step)::bigint
WHERE player_account_id = sqlc.arg(player_account_id)
  AND last_used_step < sqlc.arg(last_used_step)::bigint;

-- name: DeletePlayerAccountTOTPBackupCodes :exec
DELETE FROM player_account_totp_backup_codes
WHERE player_account_id = sqlc.arg(player_account_id);

-- name: InsertPlayerAccountTOTPBackupCodes :copyfrom
-- Bulk-inserts a fresh backup-code set in one round-trip (pgx COPY).
INSERT INTO player_account_totp_backup_codes (player_account_id, code_hash)
VALUES ($1, $2);

-- name: ConsumePlayerAccountTOTPBackupCode :one
UPDATE player_account_totp_backup_codes
SET used_at = now()
WHERE player_account_id = sqlc.arg(player_account_id)
  AND code_hash = sqlc.arg(code_hash)
  AND used_at IS NULL
RETURNING id;

-- name: CountPlayerAccountTOTPBackupCodesRemaining :one
SELECT COUNT(*)::bigint
FROM player_account_totp_backup_codes
WHERE player_account_id = sqlc.arg(player_account_id)
  AND used_at IS NULL;

-- name: CreatePlayerAccountTrustedDevice :execrows
-- 0 rows: the access of the account ended after the sign-in read
-- session_epoch. FOR SHARE makes an epoch bump and this insert run one after
-- the other. A bump that waits for this insert then deletes the new device.
INSERT INTO player_account_trusted_devices (player_account_id, token_hash, expires_at)
SELECT a.id, sqlc.arg(token_hash)::bytea, sqlc.arg(expires_at)::timestamptz
FROM player_accounts a
WHERE a.id = sqlc.arg(player_account_id)
  AND a.session_epoch = sqlc.arg(session_epoch)
  AND a.disabled_at IS NULL
FOR SHARE;

-- name: GetPlayerAccountTrustedDevice :one
SELECT id
FROM player_account_trusted_devices
WHERE token_hash = sqlc.arg(token_hash)
  AND player_account_id = sqlc.arg(player_account_id)
  AND expires_at > now();

-- name: DeletePlayerAccountTrustedDevicesForAccount :exec
DELETE FROM player_account_trusted_devices
WHERE player_account_id = sqlc.arg(player_account_id);

-- name: DeleteExpiredPlayerAccountTrustedDevices :execrows
DELETE FROM player_account_trusted_devices
WHERE expires_at < now();

-- name: RevokeOtherPlayerAccountSessions :exec
UPDATE player_account_sessions
SET revoked_at = now()
WHERE player_account_id = sqlc.arg(player_account_id)
  AND refresh_hash <> sqlc.arg(keep_refresh_hash)
  AND revoked_at IS NULL;
