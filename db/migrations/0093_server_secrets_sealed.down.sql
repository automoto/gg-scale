-- SET NOT NULL fails when a start has cleared a value: the plain secret is
-- gone, so only a database restore can go back.
DROP POLICY server_secrets_app_update ON server_secrets;
DROP POLICY server_secrets_app_insert ON server_secrets;
DROP POLICY server_secrets_app_select ON server_secrets;
ALTER TABLE server_secrets DISABLE ROW LEVEL SECURITY;
REVOKE UPDATE (value, value_enc) ON TABLE server_secrets FROM ggscale_app;
ALTER TABLE server_secrets ALTER COLUMN value SET NOT NULL;
ALTER TABLE server_secrets DROP COLUMN value_enc;
