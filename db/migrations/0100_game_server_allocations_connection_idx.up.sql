-- Finds the live allocations of a connection: the checks before a delete or
-- an address change of a connection, the stop after a grant removal, and the
-- cleanup job. CONCURRENTLY cannot run in a transaction, so this statement is
-- the only one in its file.
CREATE INDEX CONCURRENTLY IF NOT EXISTS game_server_allocations_connection_live_idx
    ON game_server_allocations (connection_id)
    WHERE released_at IS NULL AND connection_id IS NOT NULL;
