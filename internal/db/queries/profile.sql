-- name: GetProfile :one
-- display_name lives on the linked global account; NULL for anonymous /
-- unlinked players.
SELECT p.id, p.project_id, p.external_id, p.email, p.xuid, p.email_verified_at, p.created_at,
       p.friend_code, a.display_name
FROM project_players p
LEFT JOIN player_accounts a ON a.id = p.player_account_id
WHERE p.id = $1
  AND p.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND p.deleted_at IS NULL;

-- name: UpdateProfileXuid :exec
-- Self-set secondary identifier. NULL clears it. The unique partial index
-- on (project_id, xuid) rejects collisions with a constraint violation.
UPDATE project_players
SET xuid = sqlc.narg('xuid')
WHERE id = sqlc.arg('id')
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL;

-- name: StampPlayerEmailMint :execrows
-- One code mail for each player in a minute, for any address (link and
-- profile email change). Without it one session could mail codes to many
-- addresses. 0 rows: inside the cooldown.
UPDATE project_players
SET email_verification_last_sent_at = sqlc.arg(now)::timestamptz
WHERE id = sqlc.arg(id)
  AND tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND (email_verification_last_sent_at IS NULL
       OR email_verification_last_sent_at <= sqlc.arg(sent_before)::timestamptz);
