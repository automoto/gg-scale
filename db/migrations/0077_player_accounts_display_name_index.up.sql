-- For a friend request by display name.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS player_accounts_display_name_idx
    ON player_accounts (display_name);
