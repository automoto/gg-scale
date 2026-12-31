-- A server_secrets value can be sealed under the root key (SERVER_ENC_KEY).
-- value_enc holds the sealed copy, and the start clears the plain value to
-- NULL. The row and the value column stay: a host of the previous release
-- then reads no value and stops, instead of using an empty key.
--
-- This release does not keep the previous release working. The operator stops
-- every old host before the first start, and a rollback needs a database
-- restore (see the release notes).

-- The startup conversion lists the projects and fleets of all tenants
-- through a function that runs as the role of the migrations (the next
-- migration). Both tables force row level security, so that role must be a
-- superuser or have BYPASSRLS, or the function sees no row and the start
-- leaves each Steam key and fleet config value unusable. Stop here, before
-- any change, when it has neither.
DO $$
BEGIN
    IF NOT (SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user) THEN
        RAISE EXCEPTION 'the role % that runs the migrations is not a superuser and has no BYPASSRLS; nothing was changed. A superuser must run: ALTER ROLE % BYPASSRLS; then run "ggscale-server migrate force 92" and start again',
            quote_ident(current_user), quote_ident(current_user);
    END IF;
END
$$;

ALTER TABLE server_secrets ADD COLUMN value_enc bytea;
ALTER TABLE server_secrets ALTER COLUMN value DROP NOT NULL;

-- The start seals a plain value and clears it. Only these two columns change,
-- and no row is deleted.
GRANT UPDATE (value, value_enc) ON TABLE server_secrets TO ggscale_app;

-- Each UPDATE of the server leaves a sealed copy and no plain value
-- (SealServerSecret, ClearServerSecretValue, ResealServerSecret). The UPDATE
-- policy allows only that, so the app role cannot write a plain value of its
-- choice (on a database with no root key, the JWT signing key) or clear both
-- copies. A host with no root key inserts plain rows, so INSERT stays open.
-- Not FORCE: the owner (the role that runs the migrations) and a superuser
-- still restore and delete rows. The policies bind the role ggscale_app; a
-- login that can leave it (RESET ROLE) is not bound. A role that is not the
-- owner, is not ggscale_app or a member of it, and has no BYPASSRLS reads no
-- row, so such a backup role needs BYPASSRLS.
ALTER TABLE server_secrets ENABLE ROW LEVEL SECURITY;
CREATE POLICY server_secrets_app_select ON server_secrets FOR SELECT TO ggscale_app
    USING (true);
CREATE POLICY server_secrets_app_insert ON server_secrets FOR INSERT TO ggscale_app
    WITH CHECK (true);
CREATE POLICY server_secrets_app_update ON server_secrets FOR UPDATE TO ggscale_app
    USING (true)
    WITH CHECK (value IS NULL AND value_enc IS NOT NULL);

-- A release before this one reads a cleared value as no key and drops a
-- stored legacy key with no error, so it must not start against this schema.
UPDATE schema_compat SET min_bundled_version = GREATEST(min_bundled_version, 93);
