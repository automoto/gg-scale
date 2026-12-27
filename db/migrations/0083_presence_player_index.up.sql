-- Deleting a player removes this row through the foreign key, and the primary
-- key starts with the tenant. A row stays until its player goes.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS presence_player_idx
    ON presence (player_id);
