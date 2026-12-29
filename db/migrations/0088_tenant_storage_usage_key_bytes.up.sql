-- total_bytes also has the bytes of the object keys now. key_bytes is that part
-- of it. The previous release changes total_bytes and updated_at, but not
-- keys_counted_at. So when the two times differ, a server of that release wrote
-- last, and the next save counts the keys of the tenant again.
ALTER TABLE tenant_storage_usage
    ADD COLUMN key_bytes BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN keys_counted_at TIMESTAMPTZ;
