-- True when total_bytes also has the bytes of the object keys. The first save of
-- a tenant after this release adds the keys that are already stored. A release
-- from before does not count the keys of the objects that it writes in between.
ALTER TABLE tenant_storage_usage ADD COLUMN counts_keys boolean NOT NULL DEFAULT false;
