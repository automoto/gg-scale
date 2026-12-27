-- For the invite poll of a player, and for the foreign key when the player is
-- deleted.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS party_invites_target_idx
    ON party_invites (target_id);
