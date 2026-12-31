-- The CSRF token of a control panel session is computed from the session row
-- with a server key, so no secret is stored. New sessions leave csrf_secret
-- NULL, and the stored values are cleared: they are secrets at rest. A later
-- release drops the column.
--
-- DROP NOT NULL changes only the catalog (no table scan). The UPDATE touches
-- each live row of a small table: ended sessions are deleted by the sign-in
-- cleanup job, and a session lives at most 7 days. The release is a full stop
-- (migration 0093 raised the floor), so no request waits on these locks.
ALTER TABLE control_panel_sessions ALTER COLUMN csrf_secret DROP NOT NULL;
UPDATE control_panel_sessions SET csrf_secret = NULL WHERE csrf_secret IS NOT NULL;
