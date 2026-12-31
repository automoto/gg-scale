-- This migration must apply after every migration with a lower number.
--
-- The Agones backend runs as the plugin ggscale-fleet-agones now, under the
-- backend name plugin:agones and the fleet_plugin_backend grant.
--
-- 1. Rename the Agones fleets. The fleets table holds templates, so it is
--    small. game_server_allocations can be large: 0097 renames it in batches.
-- 2. Give fleet_plugin_backend, at the same scope, to each tenant and project
--    with an enabled fleet_agones_backend grant. The old rows stay (the old
--    name stays valid in the CHECK constraints), so the down migration
--    removes only the copies. An existing plugin grant row is not changed: no
--    code writes one that is off, so an off row is a deny by an operator.
--    The reason marks the rows that this migration wrote, so the down
--    migration removes only them.
-- 3. Point pending requests for fleet_agones_backend at fleet_plugin_backend,
--    so an approval gives the new grant. If the tenant already has a pending
--    request for fleet_plugin_backend, the old one is denied instead (one
--    pending request per feature).
-- 4. Raise the release floor to 98, the release that has the Agones rule of
--    the secret conversion (0098). A build without that rule treats the
--    config of a plugin:agones fleet as secret: it seals the plain values at
--    its start and on each edit, and a sealed-looking value that a tenant
--    typed stops its start. The floor is raised here, with the rename in the
--    same transaction, so such a build cannot start at any version from this
--    one on, also at a clean 96 or 97 after a recovery with migrate force.
--
-- No backend column has a CHECK constraint. Each statement is safe to run
-- again and does nothing when no row matches.
--
-- row_security = off: the statements must see the rows of every tenant. The
-- migration role either may bypass RLS, or the migration fails loudly.
SET LOCAL row_security = off;

UPDATE fleets SET backend = 'plugin:agones', updated_at = now() WHERE backend = 'agones';

INSERT INTO feature_grants (tenant_id, project_id, feature, enabled, approved_by_control_panel_user_id, reason)
SELECT tenant_id, project_id, 'fleet_plugin_backend', true, approved_by_control_panel_user_id,
       'copied from fleet_agones_backend'
FROM feature_grants
WHERE feature = 'fleet_agones_backend' AND enabled
ON CONFLICT (tenant_id, COALESCE(project_id, 0), feature) DO NOTHING;

UPDATE tenant_change_requests old
SET status = 'denied', reviewed_at = now(),
    review_reason = 'replaced by the pending fleet_plugin_backend request: the Agones backend is a plugin now'
WHERE old.status = 'pending' AND old.kind = 'feature' AND old.feature = 'fleet_agones_backend'
  AND EXISTS (
      SELECT 1 FROM tenant_change_requests cur
      WHERE cur.tenant_id = old.tenant_id AND cur.status = 'pending'
        AND cur.kind = 'feature' AND cur.feature = 'fleet_plugin_backend');

UPDATE tenant_change_requests
SET feature = 'fleet_plugin_backend'
WHERE status = 'pending' AND kind = 'feature' AND feature = 'fleet_agones_backend';

UPDATE schema_compat SET min_bundled_version = GREATEST(min_bundled_version, 98);
