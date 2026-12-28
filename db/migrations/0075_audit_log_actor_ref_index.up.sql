-- Deleting a player clears this column through the foreign key.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS audit_log_actor_ref_idx
    ON audit_log (actor_user_id)
    WHERE actor_user_id IS NOT NULL;
