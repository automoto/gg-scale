-- Finds the live fleets that use a connection, for the check before a delete
-- of the connection. CONCURRENTLY cannot run in a transaction, so this
-- statement is the only one in its file.
CREATE INDEX CONCURRENTLY IF NOT EXISTS fleets_connection_live_idx
    ON fleets (connection_id)
    WHERE deleted_at IS NULL AND connection_id IS NOT NULL;
