-- Rows of sign-ins that ended. Each lookup of them checks the end, so a delete
-- changes no answer. The queries with a limit run again until nothing is left.

-- name: DeleteEndedPlayerSessions :execrows
-- A used token stays until its own end: when it comes back, the check for a
-- stolen token needs its row.
DELETE FROM sessions
WHERE id IN (
    SELECT s.id FROM sessions s
    WHERE s.tenant_id = current_setting('app.tenant_id', true)::bigint
      AND s.expires_at < sqlc.arg(ended_before)
    ORDER BY s.expires_at
    LIMIT sqlc.arg(row_limit)
);

-- name: DeleteEndedEmailChallenges :execrows
-- The row also holds the count of wrong codes for the address, so it stays some
-- days after the last code.
DELETE FROM email_challenges
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND expires_at < sqlc.arg(ended_before)
  AND last_sent_at < sqlc.arg(ended_before)
  AND (locked_until IS NULL OR locked_until < now());

-- name: DeleteEndedPartyCodeAttempts :execrows
DELETE FROM party_code_attempts
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND window_start < sqlc.arg(ended_before)
  AND (blocked_until IS NULL OR blocked_until < now());

-- name: DeleteEndedPartyCodeIPAttempts :one
SELECT delete_ended_party_code_ip_attempts(sqlc.arg(ended_before));

-- name: DeleteEndedControlPanelSessions :execrows
DELETE FROM control_panel_sessions
WHERE id IN (
    SELECT s.id FROM control_panel_sessions s
    WHERE s.expires_at < sqlc.arg(ended_before)
    LIMIT sqlc.arg(row_limit)
);

-- name: DeleteEndedPlayerAccountSessions :execrows
DELETE FROM player_account_sessions
WHERE id IN (
    SELECT s.id FROM player_account_sessions s
    WHERE s.expires_at < sqlc.arg(ended_before)
    LIMIT sqlc.arg(row_limit)
);
