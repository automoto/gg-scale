-- A server_secrets value can be sealed under the root key (SERVER_ENC_KEY).
-- value_enc holds the sealed copy, and the start clears the plain value to
-- NULL. The row and the value column stay: a host of the previous release
-- then reads no value and stops, instead of using an empty key.
--
-- This release does not keep the previous release working. The operator stops
-- every old host before the first start, and a rollback needs a database
-- restore (see the release notes).
ALTER TABLE server_secrets ADD COLUMN value_enc bytea;
ALTER TABLE server_secrets ALTER COLUMN value DROP NOT NULL;

-- The start seals a plain value and clears it. Only these two columns change,
-- and no row is deleted.
GRANT UPDATE (value, value_enc) ON TABLE server_secrets TO ggscale_app;

-- A release before this one reads a cleared value as no key and drops a
-- stored legacy key with no error, so it must not start against this schema.
UPDATE schema_compat SET min_bundled_version = GREATEST(min_bundled_version, 93);
