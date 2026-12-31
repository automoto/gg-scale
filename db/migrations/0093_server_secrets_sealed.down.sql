-- SET NOT NULL fails when a start has cleared a value: the plain secret is
-- gone, so only a database restore can go back.
REVOKE UPDATE (value, value_enc) ON TABLE server_secrets FROM ggscale_app;
ALTER TABLE server_secrets ALTER COLUMN value SET NOT NULL;
ALTER TABLE server_secrets DROP COLUMN value_enc;
