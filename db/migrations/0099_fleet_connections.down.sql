-- Remove the fleet connections. This down migration exists for development
-- and for the migration tests. It is not a way back to an earlier release:
-- the connections and their sealed credentials are lost.
--
-- This file does not lower the release floor, which a server with
-- FLEET_PROJECT_PLUGINS set raised to 101. But the floor is read only when
-- the database version is above the newest migration of the release. After
-- the down files and "migrate force 98", a release that stops at 98 starts.
-- It ignores connection_id, so a fleet or a live server of a connection
-- would become a platform default one. So this file refuses, and changes
-- nothing, while any fleet names a connection or any allocation that is not
-- released does.
--
-- The grants and requests of fleet_connections are deleted before the CHECK
-- lists drop the name, as 0035 did for another feature.
--
-- row_security = off: the checks and the deletes must see the rows of every
-- tenant. The migration role either may bypass RLS, or the migration fails
-- loudly.
SET LOCAL row_security = off;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM fleets WHERE connection_id IS NOT NULL) THEN
        RAISE EXCEPTION 'a fleet uses a fleet connection: move each such fleet to the platform default or delete it, then run this down file again';
    END IF;
    IF EXISTS (SELECT 1 FROM game_server_allocations WHERE connection_id IS NOT NULL AND released_at IS NULL) THEN
        RAISE EXCEPTION 'a live allocation uses a fleet connection: deallocate each such server, then run this down file again';
    END IF;
END
$$;

DELETE FROM casbin_rule WHERE ptype = 'p' AND v2 = 'project:*:fleet_connection';

DELETE FROM feature_grants WHERE feature = 'fleet_connections';
DELETE FROM tenant_change_requests WHERE feature = 'fleet_connections';

ALTER TABLE tenant_change_requests DROP CONSTRAINT tenant_change_requests_feature_check;
ALTER TABLE tenant_change_requests ADD CONSTRAINT tenant_change_requests_feature_check
    CHECK (
        (kind <> 'quota_override' AND feature = ANY (ARRAY[
            'p2p_relay', 'dedicated_servers',
            'fleet_agones_backend', 'fleet_plugin_backend', 'matchmaker']))
        OR
        (kind = 'quota_override' AND feature = ANY (ARRAY[
            'projects', 'players', 'storage', 'relay_sessions', 'open_sessions']))
    );

ALTER TABLE feature_grants DROP CONSTRAINT feature_grants_feature_check;
ALTER TABLE feature_grants ADD CONSTRAINT feature_grants_feature_check
    CHECK (feature = ANY (ARRAY['p2p_relay'::text, 'dedicated_servers'::text, 'fleet_agones_backend'::text, 'fleet_plugin_backend'::text, 'matchmaker'::text]));

ALTER TABLE game_server_allocations DROP CONSTRAINT game_server_allocations_project_tenant_fkey;
ALTER TABLE fleets DROP CONSTRAINT fleets_project_tenant_fkey;
ALTER TABLE game_server_allocations DROP COLUMN stop_failed_at, DROP COLUMN stop_failures;

ALTER TABLE game_server_allocations DROP COLUMN connection_id;
ALTER TABLE fleets DROP COLUMN connection_id;

DROP TABLE fleet_connections;

ALTER TABLE projects DROP CONSTRAINT projects_id_tenant_id_key;
