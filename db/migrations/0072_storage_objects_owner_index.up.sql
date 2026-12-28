-- Deleting a player removes these rows through the foreign key. The id is for
-- ListStorageObjects, which reads the saves of one player in this order.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS storage_objects_owner_idx
    ON storage_objects (owner_user_id, id);
