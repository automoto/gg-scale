-- A banned or disabled person must not come back through its own delete request.
-- When the purge deletes such a player, a hash of its ID and of its proven
-- address stays here, and a new player with the same ID or address is refused.
-- player_account_id: the banned account. The row counts only while that ban is
-- there. NULL: an admin disabled the player in this project.
CREATE TABLE purged_player_identities (
    id                BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id         BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    project_id        BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    player_id         BIGINT NOT NULL,
    player_account_id UUID REFERENCES player_accounts(id) ON DELETE CASCADE,
    identity_hash     BYTEA NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (tenant_id, project_id, identity_hash, player_account_id)
);

CREATE INDEX purged_player_identities_account_idx ON purged_player_identities (player_account_id);

ALTER TABLE purged_player_identities ENABLE ROW LEVEL SECURITY;
ALTER TABLE purged_player_identities FORCE ROW LEVEL SECURITY;
CREATE POLICY purged_player_identities_isolation ON purged_player_identities
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

GRANT SELECT, INSERT, UPDATE, DELETE ON purged_player_identities TO ggscale_app;

-- One place for the text that is hashed: the purge writes it and each sign-in
-- compares it. The project is part of it, so that one person has a different
-- hash in each game.
CREATE FUNCTION purged_identity_hash(project_id BIGINT, kind TEXT, identity TEXT) RETURNS BYTEA
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT sha256(convert_to(project_id::text || ':' || kind || ':' || identity, 'UTF8')) $$;

-- The blocked players that already wait for deletion: during the update, a
-- server of the previous release can purge them, and it keeps no hash.
-- row_security = off: the statement must see the players of every tenant. The
-- migration role either may bypass RLS, or the migration fails loudly.
SET LOCAL row_security = off;

INSERT INTO purged_player_identities (tenant_id, project_id, player_id, player_account_id, identity_hash)
SELECT p.tenant_id, p.project_id, p.id, blocked.account_id, i.identity_hash
FROM project_players p
CROSS JOIN LATERAL (
    SELECT b.player_account_id AS account_id
    FROM player_accounts a
    JOIN tenant_player_bans b ON b.player_account_id = a.id AND b.tenant_id = p.tenant_id
    WHERE a.id = p.player_account_id
       OR (a.email = p.email AND a.email_verified_at IS NOT NULL AND p.email_verified_at IS NOT NULL)
    UNION ALL
    SELECT NULL::uuid
    WHERE p.disabled_at <> p.delete_requested_at
      AND NOT EXISTS (
          SELECT 1 FROM audit_log l
          WHERE l.tenant_id = p.tenant_id AND l.actor_user_id = p.id
            AND l.action = 'auth.disable' AND l.occurred_at = p.disabled_at)
) blocked
CROSS JOIN LATERAL (
    SELECT purged_identity_hash(p.project_id, 'id', p.external_id) AS identity_hash
    WHERE (CASE WHEN p.identity_kind IS NULL OR (p.external_id LIKE 'steam:%' AND p.identity_kind <> 'steam')
                THEN player_identity_kind_from_history(p.tenant_id, p.id, p.external_id)
                ELSE p.identity_kind
           END) <> 'generated'
    UNION ALL
    SELECT purged_identity_hash(p.project_id, 'email', lower(p.email::text))
    WHERE p.email IS NOT NULL AND p.email_verified_at IS NOT NULL
) i
WHERE p.delete_requested_at IS NOT NULL
ON CONFLICT DO NOTHING;
