-- Rename the Agones fleets back and remove the plugin grants that the up
-- migration wrote. A converted change request keeps fleet_plugin_backend: the
-- up migration kept no record of which requests it changed. This down
-- migration exists for development and for the migration tests. It is not a
-- way back to an earlier release: the release floor stays at 98 (this file
-- does not lower it), so a release that bundles fewer migrations refuses to
-- start.
SET LOCAL row_security = off;

UPDATE fleets SET backend = 'agones', updated_at = now() WHERE backend = 'plugin:agones';

DELETE FROM feature_grants
WHERE feature = 'fleet_plugin_backend' AND reason = 'copied from fleet_agones_backend';
