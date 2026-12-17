-- project_players.identity_kind: who made the external_id of the player.
--   generated: the server (anonymous sign-in, email signup, invite accept)
--   steam:     a Steam sign-in or a Steam link
--   custom:    a custom token of the game's backend
-- The owner checks of verify and the Steam link read it. The text of
-- external_id cannot say it: a custom token chooses its id freely.
--
-- NULL: a release from before this column wrote the row. Its kind is read
-- from the history of the player with player_identity_kind_from_history.
-- This migration changes no row, so it holds its table lock only for a
-- moment. The hourly player sweep (internal/jobs) stores the kind of old
-- rows with the same function, in small batches.
ALTER TABLE project_players
    ADD COLUMN identity_kind TEXT;
ALTER TABLE project_players
    ADD CONSTRAINT project_players_identity_kind_check
    CHECK (identity_kind IN ('generated', 'steam', 'custom')) NOT VALID;
-- NOT VALID: no scan of the table under the lock. Every row is NULL now, and
-- the constraint checks every later write.

-- Every sign-in that makes a player writes its audit row in the same
-- transaction (auth.anonymous, auth.steam, auth.custom_token), and audit rows
-- of a live player are never deleted. So the first of these events says how
-- the player was made. A player with no such event (email signup, invite
-- accept, a row written by hand) is read by the form of its id: only the
-- exact generated form is a generated identity.
CREATE FUNCTION player_identity_kind_from_history(p_tenant BIGINT, p_player BIGINT, p_external_id TEXT)
RETURNS TEXT
LANGUAGE sql STABLE
AS $$
    SELECT CASE
        WHEN (SELECT a.action
              FROM audit_log a
              WHERE a.tenant_id = p_tenant
                AND a.actor_user_id = p_player
                AND a.action IN ('auth.anonymous', 'auth.steam', 'auth.custom_token')
              ORDER BY a.occurred_at, a.id
              LIMIT 1) = 'auth.custom_token' THEN 'custom'
        WHEN p_external_id LIKE 'steam:%' THEN 'steam'
        WHEN p_external_id ~ '^(anon|user)_[0-9a-f]{32}$' THEN 'generated'
        ELSE 'custom'
    END
$$;
