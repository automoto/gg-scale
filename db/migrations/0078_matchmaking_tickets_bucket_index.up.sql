-- For ClaimMatchmakerBucket, which reads one bucket. matchmaking_tickets_queued_idx
-- has fleet_id and region before game_mode, and the claim compares those two in a
-- way that an index cannot use.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS matchmaking_tickets_bucket_idx
    ON matchmaking_tickets (tenant_id, project_id, mode, game_mode, created_at, entry_id)
    WHERE status = 'queued' AND claim_id IS NULL;
