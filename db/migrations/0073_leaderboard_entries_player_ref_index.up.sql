-- Deleting a player removes these rows through the foreign key.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS leaderboard_entries_player_ref_idx
    ON leaderboard_entries (player_id);
