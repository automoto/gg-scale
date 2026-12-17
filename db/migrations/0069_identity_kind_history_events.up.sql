-- player_identity_kind_from_history read "the first sign-in event" of a
-- player. That is wrong for a player that no sign-in made (email signup,
-- invite accept): a release from before the kind check let a custom token
-- sign in to any existing id and wrote auth.custom_token for it, and that
-- row was then the first one. It also missed a Steam link that a release
-- before the column made on a custom-token player with a user_ or anon_ id.
--
-- Now two exact events decide:
--   a Steam link (auth.link_steam) on a steam: id: the player signs in with
--     Steam, whatever made it;
--   a custom token made the player: its auth.custom_token row is from the
--     transaction that inserted the player, so occurred_at = created_at
--     (both are now() of that transaction).
-- A later auth.custom_token row says nothing. The form of the id decides
-- for the rest, as before.
CREATE OR REPLACE FUNCTION player_identity_kind_from_history(p_tenant BIGINT, p_player BIGINT, p_external_id TEXT)
RETURNS TEXT
LANGUAGE sql STABLE
AS $$
    SELECT CASE
        WHEN p_external_id LIKE 'steam:%' AND EXISTS (
            SELECT 1 FROM audit_log a
            WHERE a.tenant_id = p_tenant
              AND a.actor_user_id = p_player
              AND a.action = 'auth.link_steam') THEN 'steam'
        WHEN EXISTS (
            SELECT 1 FROM audit_log a
            WHERE a.tenant_id = p_tenant
              AND a.actor_user_id = p_player
              AND a.action = 'auth.custom_token'
              AND a.occurred_at = (SELECT p.created_at FROM project_players p
                                   WHERE p.tenant_id = p_tenant AND p.id = p_player)) THEN 'custom'
        WHEN p_external_id LIKE 'steam:%' THEN 'steam'
        WHEN p_external_id ~ '^(anon|user)_[0-9a-f]{32}$' THEN 'generated'
        ELSE 'custom'
    END
$$;
