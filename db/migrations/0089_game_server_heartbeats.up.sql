-- The server list: one row for each game server that reports itself. A row that
-- is not refreshed is not shown, and the write path deletes it. last_seen_at has
-- no index, so that a heartbeat changes no index.
CREATE TABLE game_server_heartbeats (
    tenant_id       BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    project_id      BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    fleet           TEXT NOT NULL,
    agones_name     TEXT NOT NULL,
    address         TEXT NOT NULL,
    region          TEXT NOT NULL DEFAULT '',
    name            TEXT NOT NULL DEFAULT '',
    current_players INTEGER NOT NULL,
    max_players     INTEGER NOT NULL,
    game_mode       TEXT NOT NULL DEFAULT '',
    level           TEXT NOT NULL DEFAULT '',
    version         TEXT NOT NULL DEFAULT '',
    last_seen_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, project_id, fleet, agones_name)
);

ALTER TABLE game_server_heartbeats ENABLE ROW LEVEL SECURITY;
ALTER TABLE game_server_heartbeats FORCE ROW LEVEL SECURITY;
CREATE POLICY game_server_heartbeats_isolation ON game_server_heartbeats
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

GRANT SELECT, INSERT, UPDATE, DELETE ON game_server_heartbeats TO ggscale_app;
