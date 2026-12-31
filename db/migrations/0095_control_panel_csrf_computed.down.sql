-- The previous code writes csrf_secret itself. The values stay random.
ALTER TABLE control_panel_sessions ALTER COLUMN csrf_secret DROP DEFAULT;
