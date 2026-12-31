-- Remove the fleet connections. This down migration exists for development
-- and for the migration tests. It is not a way back to an earlier release:
-- the connections, their sealed credentials and the link of each fleet and
-- allocation to them are lost. The release floor stays at 101 (this file
-- does not lower it), so after this file a release that bundles fewer than
-- 101 migrations still refuses to start.
--
-- The grants and requests of fleet_connections are deleted before the CHECK
-- lists drop the name, as 0035 did for another feature.
--
-- row_security = off: the deletes must see the rows of every tenant. The
-- migration role either may bypass RLS, or the migration fails loudly.
SET LOCAL row_security = off;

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

ALTER TABLE game_server_allocations DROP COLUMN connection_id;
ALTER TABLE fleets DROP COLUMN connection_id;

DROP TABLE fleet_connections;
