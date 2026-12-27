ALTER TABLE relay_nodes
    DROP COLUMN IF EXISTS drain_notified_at,
    DROP COLUMN IF EXISTS draining_since;
