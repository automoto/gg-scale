-- Supports the per-player hourly fleet cap (CountPlayerFleetAllocationsLastHour),
-- which runs on every fleet enqueue and for every roster member at commit,
-- while the per-player advisory lock is held. The partial predicate matches
-- the query's mode and allocation filters, so the planner reads only one
-- tenant's fleet matches from the last hour before it checks the roster.
-- Built CONCURRENTLY so the build does not block writes to the live
-- matchmaker_matches table; CONCURRENTLY cannot run inside a transaction, so
-- this migration holds exactly one statement (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS matchmaker_matches_fleet_alloc_created_idx
    ON matchmaker_matches (tenant_id, created_at)
    WHERE mode = 'fleet_allocation' AND allocation_id IS NOT NULL;
