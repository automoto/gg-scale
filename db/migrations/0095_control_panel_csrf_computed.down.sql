-- The previous code reads csrf_secret as the token, so each session gets a
-- new random value. Forms that are open fail one time.
UPDATE control_panel_sessions SET csrf_secret = sha256(gen_random_uuid()::text::bytea) WHERE csrf_secret IS NULL;
ALTER TABLE control_panel_sessions ALTER COLUMN csrf_secret SET NOT NULL;
