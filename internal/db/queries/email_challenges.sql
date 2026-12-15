-- A pending email address: one row for each (tenant, project, email), with the
-- code, the guess budget and the lock. It has no owner and no password. The
-- guard of each write is in its WHERE clause, so parallel requests need no
-- lock.

-- name: MintEmailChallenge :execrows
-- Signup, link and profile email change. 0 rows: a code is live or the
-- address is locked, so the caller sends nothing. The counters stay: a new
-- code must not give new guesses for the address.
INSERT INTO email_challenges (tenant_id, project_id, email, code_hash, salt, expires_at, last_sent_at)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id), sqlc.arg(email), sqlc.arg(code_hash), sqlc.arg(salt),
    sqlc.arg(expires_at), sqlc.arg(now)
)
ON CONFLICT (tenant_id, project_id, email) DO UPDATE SET
    code_hash    = EXCLUDED.code_hash,
    salt         = EXCLUDED.salt,
    expires_at   = EXCLUDED.expires_at,
    attempts     = 0,
    last_sent_at = EXCLUDED.last_sent_at
WHERE email_challenges.expires_at <= sqlc.arg(now)
  AND (email_challenges.locked_until IS NULL OR email_challenges.locked_until <= sqlc.arg(now));

-- name: ResendEmailChallenge :execrows
-- POST /v1/auth/verify/resend: a new code for a pending address. 0 rows: no
-- challenge, inside the resend cooldown, locked, or a player has proven the
-- address (a challenge can outlive the proof: an invite proves it, or a mint
-- lands after a parallel verify).
UPDATE email_challenges c
SET code_hash    = sqlc.arg(code_hash),
    salt         = sqlc.arg(salt),
    expires_at   = sqlc.arg(expires_at),
    attempts     = 0,
    last_sent_at = sqlc.arg(now)
WHERE c.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND c.project_id = sqlc.arg(project_id)
  AND c.email = sqlc.arg(email)
  AND c.last_sent_at <= sqlc.arg(sent_before)
  AND (c.locked_until IS NULL OR c.locked_until <= sqlc.arg(now))
  AND NOT EXISTS (
      SELECT 1 FROM project_players p
      WHERE p.tenant_id = c.tenant_id
        AND p.project_id = c.project_id
        AND p.email = c.email
        AND p.email_verified_at IS NOT NULL
        AND p.deleted_at IS NULL
  );

-- name: GetEmailChallenge :one
SELECT code_hash, salt, expires_at, locked_until
FROM email_challenges
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email);

-- name: ReserveEmailChallengeAttempt :one
-- Atomic check-and-bump, as ReservePlayerPasswordResetAttempt. 0 rows: the
-- code has no attempts left.
UPDATE email_challenges
SET attempts          = attempts + 1,
    lifetime_attempts = lifetime_attempts + 1
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND attempts < sqlc.arg(max_attempts)::int
RETURNING lifetime_attempts;

-- name: LockEmailChallenge :exec
UPDATE email_challenges
SET locked_until = sqlc.arg(locked_until)
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email);

-- name: ClearEmailChallengeLock :exec
-- A lock that has ended restarts the lifetime budget with it.
UPDATE email_challenges
SET lifetime_attempts = 0,
    locked_until      = NULL
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND locked_until <= sqlc.arg(now);

-- name: DeleteEmailChallenge :execrows
-- A correct code ends the challenge. The code hash is the one the caller
-- compared: 0 rows means a new code replaced it, or another request used it.
DELETE FROM email_challenges
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND code_hash = sqlc.arg(code_hash);
