UPDATE tenant_storage_usage SET total_bytes = GREATEST(0, total_bytes - key_bytes);
ALTER TABLE tenant_storage_usage DROP COLUMN key_bytes, DROP COLUMN keys_counted_at;
