-- A pending email address. A player row has an email only after proof; until
-- then the address, its code and its guess budget are here. No owner and no
-- password: the request that redeems the code says who gets the address.
CREATE TABLE email_challenges (
    tenant_id         BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    project_id        BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    email             CITEXT NOT NULL,
    code_hash         BYTEA NOT NULL,
    salt              BYTEA NOT NULL,
    expires_at        TIMESTAMPTZ NOT NULL,
    attempts          INTEGER NOT NULL DEFAULT 0,
    lifetime_attempts INTEGER NOT NULL DEFAULT 0,
    locked_until      TIMESTAMPTZ,
    last_sent_at      TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, project_id, email)
);

ALTER TABLE email_challenges ENABLE ROW LEVEL SECURITY;
ALTER TABLE email_challenges FORCE ROW LEVEL SECURITY;
CREATE POLICY email_challenges_isolation ON email_challenges
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint);

GRANT SELECT, INSERT, UPDATE, DELETE ON email_challenges TO ggscale_app;

-- An email that nobody proved leaves its row. The password stays: with it
-- gone, the session of the row could set new credentials through a link.
-- row_security = off because the update covers all tenants.
SET LOCAL row_security = off;
UPDATE project_players
SET email = NULL
WHERE email IS NOT NULL
  AND email_verified_at IS NULL;

-- In no release tag, so no release floor to raise.
ALTER TABLE project_players
    DROP COLUMN signup_pending;
