-- min_bundled_version is the newest migration the oldest release that may
-- still start against this database bundles. A contract migration raises it
-- (CONTRIBUTING.md), so a rollback to an older release fails at boot instead
-- of at runtime.
CREATE TABLE schema_compat (
    id BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id),
    min_bundled_version BIGINT NOT NULL CHECK (min_bundled_version >= 0)
);

INSERT INTO schema_compat (min_bundled_version) VALUES (0);
