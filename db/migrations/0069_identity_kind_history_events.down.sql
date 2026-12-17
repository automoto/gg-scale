-- The function body of migration 0067.
CREATE OR REPLACE FUNCTION player_identity_kind_from_history(p_tenant BIGINT, p_player BIGINT, p_external_id TEXT)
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
