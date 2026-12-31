-- The CSRF token of a control panel session is computed from the session row
-- with a server key, so no secret is stored. New sessions leave csrf_secret
-- NULL, and the stored values are cleared: they are secrets at rest. A later
-- release drops the column.
--
-- DROP NOT NULL changes only the catalog (no table scan). The UPDATE touches
-- each row of a small table: a session lives at most 7 days, and the hourly
-- sign-in cleanup job deletes a session 24 hours after it ends. The file runs
-- as one transaction, so the ACCESS EXCLUSIVE lock of the ALTER is held until
-- the UPDATE commits. The release is a full stop (migration 0093 raised the
-- floor), so no request waits on it.
ALTER TABLE control_panel_sessions ALTER COLUMN csrf_secret DROP NOT NULL;
UPDATE control_panel_sessions SET csrf_secret = NULL WHERE csrf_secret IS NOT NULL;
