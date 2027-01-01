ALTER TABLE game_server_allocations
    DROP COLUMN IF EXISTS stop_failed_at,
    DROP COLUMN IF EXISTS stop_failures;
