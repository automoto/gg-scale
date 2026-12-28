-- For a friend request by display name.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
-- A hash index: the sign-up of earlier releases accepted a name of any length,
-- and a btree refuses a value of more than about 2700 bytes.
CREATE INDEX CONCURRENTLY IF NOT EXISTS player_accounts_display_name_idx
    ON player_accounts USING hash (display_name);
