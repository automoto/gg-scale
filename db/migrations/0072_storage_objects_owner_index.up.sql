-- Deleting a player removes these rows through the foreign key.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS storage_objects_owner_idx
    ON storage_objects (owner_user_id);
