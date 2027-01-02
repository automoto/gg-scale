-- A project can have its own fleet backend connections: a plugin name, the
-- plain settings, and the sealed credentials.
--
-- 1. The table fleet_connections, with forced row level security as on the
--    other tenant tables. The app role gets no DELETE: a delete is soft
--    (deleted_at, credentials set to {}), so that an allocation keeps the
--    row of its connection and a stop can still reach its server.
-- 2. fleets.connection_id and game_server_allocations.connection_id. NULL
--    means the platform default (FLEET_BACKEND), so each row of an earlier
--    release keeps its meaning. A delete of a connection never sets them to
--    NULL: that would move a running server to the platform default.
-- 3. The feature fleet_connections in both CHECK lists, and the Casbin rows
--    of project:*:fleet_connection (the same rows as rbac.defaultPolicyCSV).
-- 4. The columns of the connection work of the cleanup job:
--    game_server_allocations.stop_failures counts the job stops of a row
--    that reached the plugin and failed, and stop_failed_at is the time of
--    the last failed job call of the row, a stop or a state call, which
--    puts the row after the others of its connection (the operator release
--    takes a row whose count reached
--    FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS). On fleet_connections,
--    job_attempted_at is the start of the last job call on the connection,
--    and job_stop_failed_at, job_reconcile_failed_at and job_probe_failed_at
--    are the times of the last failed call of each part, set back to NULL by
--    a call of that part that works. The job takes the connections that did
--    not fail, least recently tried first, on any host. The Go write paths
--    keep these columns.
-- 5. fleets and game_server_allocations (project_id, tenant_id) reference
--    projects (id, tenant_id), so a platform default fleet or row is on a
--    project of its own tenant too. Both are NOT VALID: the rows of earlier
--    releases are not scanned here; new and changed rows are checked.
--
-- This file does not raise the release floor, so an earlier release still
-- starts and a rollback stays possible. An earlier release ignores
-- fleets.connection_id and would start the server of a fleet that uses a
-- project connection on the platform default cluster. So a server with the
-- fleet connections on (FLEET_PROJECT_PLUGINS set) raises the floor to 101,
-- the version of 0101, the last file of this change, at its start, before it
-- can write a connection (raiseFleetConnectionsFloor in cmd/ggscale-server).
-- A server with them off writes no connection, and a fleet or a row can name
-- a connection only through the foreign keys below.
--
-- id has no default. The server takes it with nextval before it seals the
-- credentials, because each sealed value is bound to the id of its row; an
-- insert with no id fails instead of storing values sealed for another id.
--
-- Lock timeout: this transaction takes ACCESS EXCLUSIVE locks on projects,
-- fleets, game_server_allocations, feature_grants and tenant_change_requests.
-- A long transaction on one of them would make the migration wait, and each
-- reader of that table would wait behind the migration. So a lock wait stops
-- after 10 seconds. When that happens the start fails with "canceling
-- statement due to lock timeout", nothing of this file stays, and the version
-- stays dirty at 99. The operator ends or waits out the long transaction,
-- runs "ggscale-server migrate force 98", and starts again.
--
-- Foreign key checks skip row level security, so the keys carry the tenant:
-- - fleet_connections (project_id, tenant_id) references projects (id,
--   tenant_id), so a connection is on a project of its own tenant. This
--   needs the unique key projects (id, tenant_id). Its index build holds the
--   ACCESS EXCLUSIVE lock on projects until this transaction commits; on the
--   small projects table that is milliseconds.
-- - fleets and game_server_allocations (connection_id, project_id,
--   tenant_id) reference fleet_connections (id, project_id, tenant_id). So a
--   fleet or an allocation names only a connection of its own project and
--   tenant, and a tenant gets the same error for a connection id of another
--   tenant as for an id that does not exist.
-- They are NO ACTION, so a project or tenant delete that cascades to all
-- three tables in one statement is checked at the end of that statement.
--
-- game_server_allocations can be large, so its foreign key is NOT VALID: each
-- existing row has NULL, which a foreign key never checks, and new rows are
-- checked. A VALIDATE would scan the table for no gain. fleets is small, so
-- its foreign key is checked at once.
--
-- No role guard and no row_security = off: no statement here reads or
-- writes a tenant row. The new CHECK lists accept every value of the old
-- ones, and a foreign key on a new column that is NULL in each row has
-- nothing to check. The keys to projects (id, tenant_id) are NOT VALID, so
-- they read no row that exists.

SET LOCAL lock_timeout = '10s';

ALTER TABLE projects ADD CONSTRAINT projects_id_tenant_id_key UNIQUE (id, tenant_id);

CREATE TABLE fleet_connections (
    id bigint NOT NULL,
    tenant_id bigint NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    project_id bigint NOT NULL,
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 64),
    plugin text NOT NULL CHECK (plugin ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    settings jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(settings) = 'object'),
    credentials jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(credentials) = 'object'),
    version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
    locked_version bigint NOT NULL DEFAULT 1 CHECK (locked_version > 0),
    health_class text CHECK (health_class IN ('ok', 'address_refused', 'unreachable', 'tls', 'credentials', 'permissions', 'timeout', 'plugin', 'unknown')),
    health_checked_at timestamptz,
    job_attempted_at timestamptz,
    job_stop_failed_at timestamptz,
    job_reconcile_failed_at timestamptz,
    job_probe_failed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    PRIMARY KEY (id),
    UNIQUE (id, project_id, tenant_id),
    CONSTRAINT fleet_connections_project_fkey
        FOREIGN KEY (project_id, tenant_id) REFERENCES projects (id, tenant_id) ON DELETE CASCADE
);

CREATE SEQUENCE fleet_connections_id_seq OWNED BY fleet_connections.id;

CREATE UNIQUE INDEX fleet_connections_project_name_live_uidx ON fleet_connections (project_id, name) WHERE deleted_at IS NULL;
CREATE INDEX fleet_connections_tenant_idx ON fleet_connections (tenant_id);

ALTER TABLE fleet_connections ENABLE ROW LEVEL SECURITY;
ALTER TABLE fleet_connections FORCE ROW LEVEL SECURITY;
CREATE POLICY fleet_connections_isolation ON fleet_connections
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

GRANT SELECT, INSERT, UPDATE ON fleet_connections TO ggscale_app;
GRANT SELECT, USAGE ON SEQUENCE fleet_connections_id_seq TO ggscale_app;

ALTER TABLE fleets ADD COLUMN connection_id bigint;
ALTER TABLE fleets ADD CONSTRAINT fleets_connection_fkey
    FOREIGN KEY (connection_id, project_id, tenant_id) REFERENCES fleet_connections (id, project_id, tenant_id);

ALTER TABLE game_server_allocations ADD COLUMN connection_id bigint;
ALTER TABLE game_server_allocations ADD CONSTRAINT game_server_allocations_connection_fkey
    FOREIGN KEY (connection_id, project_id, tenant_id) REFERENCES fleet_connections (id, project_id, tenant_id) NOT VALID;

ALTER TABLE game_server_allocations
    ADD COLUMN stop_failures integer NOT NULL DEFAULT 0,
    ADD COLUMN stop_failed_at timestamptz;

ALTER TABLE fleets ADD CONSTRAINT fleets_project_tenant_fkey
    FOREIGN KEY (project_id, tenant_id) REFERENCES projects (id, tenant_id) NOT VALID;
ALTER TABLE game_server_allocations ADD CONSTRAINT game_server_allocations_project_tenant_fkey
    FOREIGN KEY (project_id, tenant_id) REFERENCES projects (id, tenant_id) NOT VALID;

ALTER TABLE feature_grants DROP CONSTRAINT feature_grants_feature_check;
ALTER TABLE feature_grants ADD CONSTRAINT feature_grants_feature_check
    CHECK (feature = ANY (ARRAY['p2p_relay'::text, 'dedicated_servers'::text, 'fleet_agones_backend'::text, 'fleet_plugin_backend'::text, 'matchmaker'::text, 'fleet_connections'::text]));

ALTER TABLE tenant_change_requests DROP CONSTRAINT tenant_change_requests_feature_check;
ALTER TABLE tenant_change_requests ADD CONSTRAINT tenant_change_requests_feature_check
    CHECK (
        (kind <> 'quota_override' AND feature = ANY (ARRAY[
            'p2p_relay', 'dedicated_servers',
            'fleet_agones_backend', 'fleet_plugin_backend', 'matchmaker',
            'fleet_connections']))
        OR
        (kind = 'quota_override' AND feature = ANY (ARRAY[
            'projects', 'players', 'storage', 'relay_sessions', 'open_sessions']))
    );

-- The tenant owner creates, changes, tests and deletes a connection. A fleet
-- operator reads it and moves a fleet to it (a fleet change). The platform
-- admin can do all that a tenant owner can.
INSERT INTO casbin_rule (ptype, v0, v1, v2, v3) VALUES
    ('p', 'role:platform_admin', '*', 'project:*:fleet_connection', '*'),
    ('p', 'role:tenant_owner', '*', 'project:*:fleet_connection', '*'),
    ('p', 'role:fleet_operator', '*', 'project:*:fleet_connection', 'read')
ON CONFLICT DO NOTHING;
