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
