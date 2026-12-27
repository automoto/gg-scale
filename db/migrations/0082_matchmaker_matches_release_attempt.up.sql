-- When the cleanup last tried to release the server of an unclaimed match. The
-- next run starts with the servers that waited longest, so a server that does
-- not answer cannot keep the others from being released.
ALTER TABLE matchmaker_matches
    ADD COLUMN IF NOT EXISTS release_attempted_at TIMESTAMPTZ;
