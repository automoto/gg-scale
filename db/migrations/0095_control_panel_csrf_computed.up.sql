-- The CSRF token of a control panel session is computed from the session row
-- with a server key. No code of this release reads csrf_secret. The column
-- stays so that a host of the previous release that still runs keeps a random
-- secret for each session and refuses a request with no token. A later
-- release drops the column.
--
-- New rows take the default: 32 bytes from gen_random_bytes (pgcrypto, in the
-- baseline), which reads the strong random source of the server. The stored
-- values are replaced with new random bytes: the old ones were the tokens
-- that browsers saw, and they are secrets at rest.
--
-- SET DEFAULT changes only the catalog. The UPDATE touches each row of a
-- small table: a session lives at most 7 days, and the hourly sign-in cleanup
-- job deletes a session 24 hours after it ends. The file runs as one
-- transaction, so the ACCESS EXCLUSIVE lock of the ALTER is held until the
-- UPDATE commits. The release is a full stop (migration 0093 raised the
-- floor), so no request waits on it.
ALTER TABLE control_panel_sessions ALTER COLUMN csrf_secret SET DEFAULT public.gen_random_bytes(32);
UPDATE control_panel_sessions SET csrf_secret = public.gen_random_bytes(32);
