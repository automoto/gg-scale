-- True while the unverified email on a row came from POST /v1/auth/signup.
-- No session exists for such a row, so a later signup may mint a new code
-- for it and verify may set its password. Every other write of email clears it.
ALTER TABLE project_players
    ADD COLUMN signup_pending boolean NOT NULL DEFAULT false;

-- Pending signups from before this column: the generated id shape, no account
-- and no session. row_security = off because the backfill covers all tenants.
SET LOCAL row_security = off;
UPDATE project_players p
SET signup_pending = true
WHERE p.email IS NOT NULL
  AND p.email_verified_at IS NULL
  AND p.deleted_at IS NULL
  AND p.player_account_id IS NULL
  AND p.external_id ~ '^user_[0-9a-f]{32}$'
  AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.player_id = p.id);
