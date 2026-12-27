-- Deleting a player removes these rows through the foreign key.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS matchmaking_tickets_player_idx
    ON matchmaking_tickets (player_id);
