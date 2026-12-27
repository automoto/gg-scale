-- When the drain of a relay started. Players move for free, and get the drain
-- notice, only for a limited time after it. It stays when the relay is active
-- again. NULL before the first drain. drain_notified_at is the time of the last
-- notice.
ALTER TABLE relay_nodes
    ADD COLUMN IF NOT EXISTS draining_since TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS drain_notified_at TIMESTAMPTZ;
