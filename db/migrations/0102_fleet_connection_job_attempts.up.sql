-- The cleanup job stops the rows that failed least recently first, so a row
-- that keeps failing gives up its turn. The Go write paths keep these
-- columns; the previous release does not read them.
--
-- stop_failures counts the job stops of a row that reached the plugin and
-- failed; stop_failed_at is the time of the last one. The operator release
-- takes a row whose count reached FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS.
ALTER TABLE game_server_allocations
    ADD COLUMN IF NOT EXISTS stop_failures integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS stop_failed_at timestamp with time zone;
