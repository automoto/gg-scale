-- Rename the Agones fleets back and remove the plugin grants that the up
-- migration wrote. A converted change request keeps fleet_plugin_backend: the
-- previous release reads that value, and the up migration kept no record of
-- which requests it changed.
SET LOCAL row_security = off;

UPDATE fleets SET backend = 'agones', updated_at = now() WHERE backend = 'plugin:agones';

DELETE FROM feature_grants
WHERE feature = 'fleet_plugin_backend' AND reason = 'copied from fleet_agones_backend';
