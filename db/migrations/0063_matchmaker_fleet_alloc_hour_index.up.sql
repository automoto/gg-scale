-- For the per-player hourly fleet cap (CountPlayerFleetAllocationsLastHour),
-- which runs on every fleet enqueue and for every roster member at commit.
-- CONCURRENTLY cannot run inside a transaction, so this migration holds
-- exactly one statement (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS matchmaker_matches_fleet_alloc_created_idx
    ON matchmaker_matches (tenant_id, created_at)
    WHERE mode = 'fleet_allocation' AND allocation_id IS NOT NULL;
