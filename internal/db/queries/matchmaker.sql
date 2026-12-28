-- name: InsertMatchmakingTicket :one
INSERT INTO matchmaking_tickets (
    tenant_id, project_id, fleet_id, player_id, region, game_mode, attributes,
    mode, min_count, max_count, count_multiple, allow_cross_region,
    query, string_properties, numeric_properties, expires_at
)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15
)
RETURNING id, entry_id, status::text AS status, created_at;

-- name: LockTicketMatchID :one
-- The lock makes this wait for a commit that still runs.
SELECT match_id FROM matchmaking_tickets
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
FOR SHARE;

-- name: GetMatchmakingTicket :one
SELECT id, entry_id, party_id, tenant_id, project_id, fleet_id, player_id, region, game_mode,
       attributes, status::text AS status, match_address, match_protocol,
       mode, match_id, min_count, max_count, count_multiple,
       allow_cross_region, query, string_properties, numeric_properties,
       created_at, matched_at, expires_at, failure_reason
FROM matchmaking_tickets
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND player_id = sqlc.arg(player_id);

-- name: ExpirePlayerQueuedTicket :execrows
-- TTL-expire this player's stale queued ticket ahead of a re-enqueue. An
-- expired-but-unswept ticket still occupies the one-active unique index (the
-- index predicate can't be time-aware), so without this the player is locked
-- out of re-queuing until the periodic sweeper runs. Mirrors
-- ExpireMatchmakerTickets but scoped to the one player; claimed tickets are
-- left for the claim path to settle.
UPDATE matchmaking_tickets
SET status = 'failed',
    failure_reason = 'expired'
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND player_id = sqlc.arg(player_id)
  AND status = 'queued'
  AND claim_id IS NULL
  AND expires_at IS NOT NULL
  AND expires_at < now();

-- name: GetQueuedTicketForPlayer :one
-- The player's current queued ticket in the project, if any. Used to surface
-- the active ticket id in the 409 when a second create hits the one-active
-- unique index.
SELECT id
FROM matchmaking_tickets
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND player_id = sqlc.arg(player_id)
  AND status = 'queued'
ORDER BY id
LIMIT 1;

-- name: CancelMatchmakingTicket :one
-- Cancelling a claimed-but-not-yet-committed ticket is allowed: the worker's
-- CommitClaim will find zero rows and deallocate the orphan server.
UPDATE matchmaking_tickets
SET status           = 'cancelled',
    claim_id         = NULL,
    claimed_at       = NULL,
    claim_expires_at = NULL
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND player_id = sqlc.arg(player_id)
  AND status = 'queued'
RETURNING id;

-- name: ListReadyMatchmakerBuckets :many
-- Region is a bucket dimension only for fleet_allocation (the server must
-- be placed in a concrete region); non-fleet modes mix regions inside one
-- bucket and the worker applies the soft-region grouping rules in Go.
-- HAVING leaves out the buckets that have too few players for any match, so
-- players who wait alone in their own game_mode cost no claim in each pass.
SELECT tenant_id, project_id, mode, fleet_id,
       (CASE WHEN mode = 'fleet_allocation' THEN region ELSE '' END)::text AS region,
       game_mode, count(*) AS ticket_count
FROM matchmaking_tickets
WHERE status = 'queued'
  AND claim_id IS NULL
  AND (expires_at IS NULL OR expires_at > now())
GROUP BY tenant_id, project_id, mode, fleet_id,
         CASE WHEN mode = 'fleet_allocation' THEN region ELSE '' END,
         game_mode
HAVING count(*) >= min(min_count)
ORDER BY tenant_id, project_id, mode, fleet_id, region, game_mode;

-- name: ListWaitingMatchmakerTickets :many
-- The oldest waiting tickets of a bucket. It has no lock and writes nothing:
-- the claim checks each ticket again. The tickets of an entry are together.
SELECT t.id, t.entry_id, t.party_id, t.tenant_id, t.project_id, t.fleet_id, t.player_id, t.region,
       t.game_mode, t.attributes, t.status::text AS status,
       t.match_address, t.match_protocol, t.mode, t.min_count, t.max_count,
       t.count_multiple, t.allow_cross_region, t.query,
       t.string_properties, t.numeric_properties, t.created_at, t.matched_at
FROM matchmaking_tickets t
WHERE t.status = 'queued'
  AND t.claim_id IS NULL
  AND t.tenant_id = sqlc.arg(tenant_id) AND t.project_id = sqlc.arg(project_id)
  AND (t.expires_at IS NULL OR t.expires_at > now())
  AND t.mode = sqlc.arg(mode)
  AND t.fleet_id IS NOT DISTINCT FROM sqlc.narg(fleet_id)::bigint
  AND (t.mode <> 'fleet_allocation' OR t.region = sqlc.arg(region))
  AND t.game_mode = sqlc.arg(game_mode)
ORDER BY t.created_at, t.entry_id, t.id
LIMIT sqlc.arg('limit')::int;

-- name: ClaimMatchmakerBucket :many
-- Bound the player count without splitting entries. The oldest entry can
-- exceed a small budget so it is never starved. Their tickets
-- stay 'queued'; only claim_id/claimed_at/claim_expires_at are set, so a
-- subsequent ClaimBucket (different worker) skips them. The caller commits
-- via CommitMatchmakerTickets (success) or ReleaseMatchmakerTickets (failure);
-- a crashed caller's claim is released by the sweeper once
-- claim_expires_at < now(). fleet_id is NULL for non-fleet modes, hence
-- IS NOT DISTINCT FROM. With ticket_ids, only the entries of these tickets are
-- claimed.
WITH candidates AS MATERIALIZED (
    SELECT e.id,e.created_at,
           (SELECT count(*) FROM matchmaking_tickets mt WHERE mt.entry_id=e.id) AS players
    FROM matchmaking_entries e
    WHERE e.status='queued'
      AND e.tenant_id=sqlc.arg(tenant_id) AND e.project_id=sqlc.arg(project_id)
      AND (sqlc.narg(ticket_ids)::bigint[] IS NULL OR e.id IN (
        SELECT mt.entry_id FROM matchmaking_tickets mt WHERE mt.id = ANY(sqlc.narg(ticket_ids)::bigint[])))
      AND EXISTS (
        SELECT 1 FROM matchmaking_tickets mt WHERE mt.entry_id=e.id
         AND mt.tenant_id=sqlc.arg(tenant_id) AND mt.project_id=sqlc.arg(project_id)
         AND mt.status='queued' AND mt.claim_id IS NULL
         AND (mt.expires_at IS NULL OR mt.expires_at>now())
         AND mt.mode=sqlc.arg(mode)
         AND mt.fleet_id IS NOT DISTINCT FROM sqlc.narg(fleet_id)::bigint
         AND (mt.mode<>'fleet_allocation' OR mt.region=sqlc.arg(region))
         AND mt.game_mode=sqlc.arg(game_mode)
      )
      AND NOT EXISTS (SELECT 1 FROM matchmaking_tickets mt WHERE mt.entry_id=e.id
        AND (mt.status<>'queued' OR mt.claim_id IS NOT NULL OR mt.expires_at<=now()))
    ORDER BY e.created_at,e.id
    LIMIT sqlc.arg('limit')::int
    FOR UPDATE SKIP LOCKED
), budgeted AS (
    SELECT id, sum(players) OVER (ORDER BY created_at,id) AS player_count,
           row_number() OVER (ORDER BY created_at,id) AS position
    FROM candidates
)
UPDATE matchmaking_tickets t
SET claim_id         = sqlc.arg('claim_id')::uuid,
    claimed_at       = now(),
    claim_expires_at = now() + sqlc.arg('ttl')::interval
FROM budgeted c
WHERE t.entry_id = c.id
  AND (c.player_count <= sqlc.arg('limit')::int OR c.position = 1)
  -- The candidates snapshot can predate another worker's committed claim.
  -- Postgres re-checks only this WHERE against the newest row version, so
  -- the claim conditions must be here too, or a waiting claim overwrites it.
  AND t.status = 'queued'
  AND t.claim_id IS NULL
RETURNING t.id, t.entry_id, t.party_id, t.tenant_id, t.project_id, t.fleet_id, t.player_id, t.region,
          t.game_mode, t.attributes, t.status::text AS status,
          t.match_address, t.match_protocol, t.mode, t.min_count, t.max_count,
          t.count_multiple, t.allow_cross_region, t.query,
          t.string_properties, t.numeric_properties, t.created_at, t.matched_at;

-- name: ListBlockedMatchmakerTickets :many
-- The given tickets whose player may not play: disabled, removed from the
-- project or banned. The ban rule is the one of IsPlayerBannedByTenant.
SELECT t.id
FROM matchmaking_tickets t
JOIN project_players u ON u.id = t.player_id
WHERE t.id = ANY (sqlc.arg(ticket_ids)::bigint[])
  AND (u.disabled_at IS NOT NULL OR u.unlinked_at IS NOT NULL OR u.deleted_at IS NOT NULL
       OR EXISTS (
           SELECT 1
           FROM player_accounts a
           JOIN tenant_player_bans b ON b.player_account_id = a.id AND b.tenant_id = u.tenant_id
           WHERE a.id = u.player_account_id
              OR (a.email = u.email AND a.email_verified_at IS NOT NULL AND u.email_verified_at IS NOT NULL)));

-- name: CancelMatchmakerTickets :exec
-- The caller holds the entry locks and settles the entries.
UPDATE matchmaking_tickets
SET status           = 'cancelled',
    claim_id         = NULL,
    claimed_at       = NULL,
    claim_expires_at = NULL
WHERE id = ANY (sqlc.arg(ticket_ids)::bigint[])
  AND status = 'queued';

-- name: CommitMatchmakerTickets :execrows
-- Flip the given still-queued tickets holding this claim_id to 'matched'
-- and stamp the match id, address + protocol. Rows that drifted (cancelled,
-- swept) won't match the WHERE and are excluded — the caller compares
-- rows-affected and deallocates the orphan server when 0.
UPDATE matchmaking_tickets
SET status           = 'matched',
    match_id         = sqlc.arg('match_id'),
    match_address    = sqlc.arg('match_address'),
    match_protocol   = sqlc.arg('match_protocol'),
    matched_at       = now(),
    claim_id         = NULL,
    claimed_at       = NULL,
    claim_expires_at = NULL
WHERE claim_id = sqlc.arg('claim_id')::uuid
  AND id = ANY (sqlc.arg(ticket_ids)::bigint[])
  AND status = 'queued' AND claim_expires_at>now() AND (expires_at IS NULL OR expires_at>now());

-- name: ReleaseMatchmakerTickets :one
-- Worker-driven release of one failed group: the resolver (allocator,
-- session creator) failed. Bump allocation_attempts; flip to 'failed' on
-- the Nth attempt, stamping the structured reason. Returns how many tickets
-- flipped to 'failed' this call so the caller can meter the
-- attempts_exhausted failure counter without re-reading the rows.
WITH released AS (
    UPDATE matchmaking_tickets
    SET claim_id            = NULL,
        claimed_at          = NULL,
        claim_expires_at    = NULL,
        allocation_attempts = allocation_attempts + 1,
        status = CASE
            WHEN allocation_attempts + 1 >= sqlc.arg('max_attempts')::int
                THEN 'failed'::ticket_status
            ELSE status
        END,
        failure_reason = CASE
            WHEN allocation_attempts + 1 >= sqlc.arg('max_attempts')::int
                THEN 'attempts_exhausted'
            ELSE failure_reason
        END
    WHERE claim_id = sqlc.arg('claim_id')::uuid
      AND id = ANY (sqlc.arg(ticket_ids)::bigint[])
      AND status = 'queued'
    RETURNING status
)
SELECT count(*) FILTER (WHERE status = 'failed')::bigint AS failed
FROM released;

-- name: LockMatchmakerClaimEntries :exec
-- Locks the entries of a claim, in the order of every other path that changes
-- their tickets, so a return cannot deadlock with another worker's claim.
SELECT e.id FROM matchmaking_entries e
WHERE e.id IN (SELECT entry_id FROM matchmaking_tickets
               WHERE claim_id = sqlc.arg('claim_id')::uuid)
ORDER BY e.id
FOR UPDATE;

-- name: ReturnMatchmakerClaim :execrows
-- Un-claim whatever the claim still holds without penalty: tickets that
-- didn't fit a group this pass simply go back to waiting.
UPDATE matchmaking_tickets
SET claim_id         = NULL,
    claimed_at       = NULL,
    claim_expires_at = NULL
WHERE claim_id = sqlc.arg('claim_id')::uuid
  AND status = 'queued';

-- name: ReturnMatchmakerTicketsByID :execrows
-- Penalty-free un-claim of specific still-queued tickets holding this claim:
-- the survivors of a short commit go back to waiting without an attempt bump.
-- Drifted tickets (cancelled/failed) are no longer 'queued' and are skipped.
UPDATE matchmaking_tickets
SET claim_id         = NULL,
    claimed_at       = NULL,
    claim_expires_at = NULL
WHERE claim_id = sqlc.arg('claim_id')::uuid
  AND id = ANY (sqlc.arg(ticket_ids)::bigint[])
  AND status = 'queued';

-- name: SweepStaleMatchmakerClaims :one
-- Release every claim whose lease has expired. Same accounting as
-- ReleaseMatchmakerClaim (bump attempts, fail at the cap). Runs out of a
-- detached context so it isn't tied to any request lifetime. Returns the
-- number of claims released and, of those, how many flipped to 'failed' at
-- the cap so the caller can meter the attempts_exhausted failure counter.
WITH released AS (
    UPDATE matchmaking_tickets
    SET claim_id            = NULL,
        claimed_at          = NULL,
        claim_expires_at    = NULL,
        allocation_attempts = allocation_attempts + 1,
        status = CASE
            WHEN allocation_attempts + 1 >= sqlc.arg('max_attempts')::int
                THEN 'failed'::ticket_status
            ELSE status
        END,
        failure_reason = CASE
            WHEN allocation_attempts + 1 >= sqlc.arg('max_attempts')::int
                THEN 'attempts_exhausted'
            ELSE failure_reason
        END
    WHERE claim_id IS NOT NULL
      AND status = 'queued'
      AND claim_expires_at < now()
    RETURNING status
)
SELECT count(*)::bigint AS released,
       count(*) FILTER (WHERE status = 'failed')::bigint AS failed
FROM released;

-- name: ExpireMatchmakerTickets :execrows
-- TTL enforcement: unclaimed queued tickets past expires_at flip to 'failed'
-- with the structured reason 'expired'. Claimed tickets are left alone — the
-- claim path settles them.
UPDATE matchmaking_tickets
SET status = 'failed',
    failure_reason = 'expired'
WHERE status = 'queued'
  AND claim_id IS NULL
  AND expires_at IS NOT NULL
  AND expires_at < now();

-- name: MatchmakerQueueStats :many
-- Cross-tenant queue-depth + oldest-queued-ticket age, sampled by the
-- observability collector for the queue gauges. Privileged: runs over the
-- bootstrap role (no tenant GUC), mirroring the sweeper's scan. Region is a
-- bucket dimension only for fleet_allocation; blanked for other modes so the
-- gauge label set matches the worker's buckets. Deliberately does NOT group by
-- game_mode: that column is developer-supplied free text, so labelling the
-- Prometheus gauges with it would make the series count unbounded.
SELECT mode,
       (CASE WHEN mode = 'fleet_allocation' THEN region ELSE '' END)::text AS region,
       count(*)::bigint AS depth,
       EXTRACT(EPOCH FROM (now() - min(created_at)))::float8 AS oldest_age_seconds
FROM matchmaking_tickets
WHERE status = 'queued'
  AND claim_id IS NULL
  AND (expires_at IS NULL OR expires_at > now())
GROUP BY mode, CASE WHEN mode = 'fleet_allocation' THEN region ELSE '' END;

-- name: ListMatchmakerBucketsForProject :many
-- Control panel matchmaker page: queue depth per (mode, region, game_mode)
-- bucket for the current tenant's project, plus oldest queued ticket and
-- the min/max count spread so operators can spot stuck buckets at a glance.
SELECT mode,
       region,
       game_mode,
       status::text AS status,
       count(*)::bigint AS ticket_count,
       min(created_at)::timestamptz AS oldest,
       min(min_count)::int AS min_count_low,
       max(max_count)::int AS max_count_high
FROM matchmaking_tickets
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
GROUP BY mode, region, game_mode, status
ORDER BY mode, region, game_mode, status;

-- name: ListMatchmakerBucketsPageForProject :many
-- Same buckets as ListMatchmakerBucketsForProject, one page at a time.
-- Keyset-paginated on the bucket key (mode, region, game_mode, status).
-- has_after false starts at the first bucket. The caller reads one row more
-- than the page.
SELECT mode,
       region,
       game_mode,
       status::text AS status,
       count(*)::bigint AS ticket_count,
       min(created_at)::timestamptz AS oldest,
       min(min_count)::int AS min_count_low,
       max(max_count)::int AS max_count_high
FROM matchmaking_tickets
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
GROUP BY mode, region, game_mode, status
HAVING NOT sqlc.arg(has_after)::boolean
    OR (mode, region, game_mode, status::text)
       > (sqlc.arg(after_mode)::text, sqlc.arg(after_region)::text, sqlc.arg(after_game_mode)::text, sqlc.arg(after_status)::text)
ORDER BY mode, region, game_mode, status
LIMIT sqlc.arg(row_limit);

-- name: CountMatchmakerMatchesByMode :many
-- Control panel matchmaker page: matches formed per mode within the retention
-- window (rows are GC'd after MatchTTL, so this reads as "recent matches").
SELECT mode, count(*)::bigint AS match_count
FROM matchmaker_matches
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
GROUP BY mode
ORDER BY mode;

-- name: InsertMatchmakerMatch :exec
INSERT INTO matchmaker_matches (
    id, tenant_id, project_id, mode, fleet_id, address, protocol,
    session_id, join_code, allocation_id, claimed_at, roster, expires_at,
    host_player_id
)
VALUES (
    sqlc.arg(id),
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id), sqlc.arg(mode), sqlc.narg(fleet_id),
    sqlc.arg(address), sqlc.arg(protocol), sqlc.arg(session_id),
    sqlc.arg(join_code), sqlc.narg(allocation_id), sqlc.narg(claimed_at),
    sqlc.arg(roster), sqlc.arg(expires_at), sqlc.narg(host_player_id)
);

-- name: GetMatchmakerMatch :one
SELECT id, tenant_id, project_id, mode, fleet_id, address, protocol,
       session_id, join_code, roster, created_at, expires_at, allocation_id,
       claimed_at, host_player_id, release_attempted_at
FROM matchmaker_matches
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id);

-- name: ClaimMatchmakerMatch :one
-- Poll/realtime delivery claims only live matches. The expiry guard prevents a
-- late poll from reviving an allocation after the GC lease has elapsed. It uses
-- the real time: now() is the start of the transaction, and the cleanup job can
-- end the match after that.
UPDATE matchmaker_matches
SET claimed_at = COALESCE(claimed_at, now())
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND expires_at > clock_timestamp()
RETURNING id, tenant_id, project_id, mode, fleet_id, address, protocol,
          session_id, join_code, roster, created_at, expires_at, allocation_id,
          claimed_at, host_player_id, release_attempted_at;

-- name: CountPlayerFleetAllocationsLastHour :one
-- Fleet-allocation matches this player was part of in the last hour, claimed
-- or not. Matches are kept for MatchTTL (24h), longer than the window.
SELECT count(*)::bigint AS recent
FROM matchmaker_matches
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND mode = 'fleet_allocation'
  AND allocation_id IS NOT NULL
  AND created_at > now() - interval '1 hour'
  AND roster @> jsonb_build_array(jsonb_build_object('player_id', sqlc.arg(player_id)::bigint));

-- name: CountPlayerLiveFleetAllocations :one
-- Unclaimed, unexpired fleet-allocation matches this player still holds. The
-- per-player cap counts these at enqueue time so a player can't loop
-- enqueue -> matched -> abandon to hoard dedicated servers until the 24h GC.
-- Fleet matches carry no host, so the player is found via the roster.
SELECT count(*)::bigint AS live
FROM matchmaker_matches
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND mode = 'fleet_allocation'
  AND allocation_id IS NOT NULL
  AND claimed_at IS NULL
  AND expires_at > now()
  AND roster @> jsonb_build_array(jsonb_build_object('player_id', sqlc.arg(player_id)::bigint));

-- name: ListExpiredUnclaimedMatchmakerAllocations :many
-- GC candidates whose allocation lease elapsed without a poll or realtime
-- delivery, the longest wait since the last attempt first. Privileged — runs
-- without a tenant GUC.
SELECT id, tenant_id, COALESCE(allocation_id, 0)::bigint AS allocation_id
FROM matchmaker_matches
WHERE allocation_id IS NOT NULL
  AND claimed_at IS NULL
  AND expires_at < now()
ORDER BY release_attempted_at NULLS FIRST, expires_at, id;

-- name: ListTenantsWithUnclaimedFleetMatches :many
-- Privileged — runs without a tenant GUC.
SELECT DISTINCT tenant_id
FROM matchmaker_matches
WHERE allocation_id IS NOT NULL
  AND claimed_at IS NULL
  AND expires_at > now()
  AND created_at < now() - sqlc.arg(unclaimed_for)::interval;

-- name: ExpireUnclaimedFleetMatches :execrows
-- Ends the lease of a match server that no player asked for. A later poll then
-- cannot claim it.
UPDATE matchmaker_matches
SET expires_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND allocation_id IS NOT NULL
  AND claimed_at IS NULL
  AND expires_at > now()
  AND created_at < now() - sqlc.arg(unclaimed_for)::interval;

-- name: MarkMatchmakerReleaseAttempt :exec
-- Written before the call to the backend, which can use all the time of the run.
UPDATE matchmaker_matches
SET release_attempted_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id);

-- name: DeleteExpiredUnclaimedMatchmakerMatch :execrows
-- Delete only after its allocation has been successfully deallocated. The
-- guards make retries and a concurrent cleanup safe. A row stays for an hour,
-- because CountPlayerFleetAllocationsLastHour counts it.
DELETE FROM matchmaker_matches
WHERE id = sqlc.arg(id)
  AND allocation_id IS NOT NULL
  AND claimed_at IS NULL
  AND expires_at < now()
  AND created_at < now() - interval '1 hour';

-- name: LockPlayerForFleetAllocation :exec
-- Transaction-scoped advisory lock serializing the per-player fleet-allocation
-- cap. The enqueue check and the worker's match insert are separate
-- transactions, so without it a ticket enqueued while an earlier one is still
-- allocating counts a stale total and both commit. Released on commit/rollback.
SELECT pg_advisory_xact_lock(hashtextextended('fleet_alloc_cap', sqlc.arg('player_id')));

-- name: DeleteUnclaimedMatchmakerMatch :execrows
-- Drop a match whose tickets never committed, once its backend server has been
-- released. Same guards as the GC delete above minus the expiry, because this
-- runs immediately rather than waiting out the match TTL: until the row is
-- gone it still counts against the player's live-allocation cap.
DELETE FROM matchmaker_matches
WHERE id = sqlc.arg(id)
  AND allocation_id IS NOT NULL
  AND claimed_at IS NULL;

-- name: DeleteExpiredMatchmakerMatches :execrows
-- Drop expired matches that do not need allocation cleanup. Unclaimed fleet
-- matches stay until the backend deallocation above succeeds.
DELETE FROM matchmaker_matches
WHERE expires_at < now()
  AND (allocation_id IS NULL OR claimed_at IS NOT NULL);

-- name: DeleteTerminalMatchmakerTickets :execrows
-- GC (River job, leader-elected): drop matched/cancelled/failed tickets
-- older than the retention interval. Privileged — runs without a tenant GUC.
-- Anchored on when the ticket became terminal (matched_at for matched
-- tickets, created_at otherwise) so a matched ticket isn't purged before its
-- paired match row's retention window — otherwise a poll would 404 while the
-- match is still recoverable.
DELETE FROM matchmaking_tickets
WHERE status <> 'queued'
  AND COALESCE(matched_at, created_at) < now() - sqlc.arg(retention)::interval;

-- name: DeleteTerminalMatchmakingEntries :execrows
-- Keep entries while a retained ticket or current party still references them.
DELETE FROM matchmaking_entries e
WHERE e.status <> 'queued'
  AND e.created_at < now() - sqlc.arg(retention)::interval
  AND NOT EXISTS (SELECT 1 FROM matchmaking_tickets t WHERE t.entry_id=e.id)
  AND NOT EXISTS (SELECT 1 FROM parties p WHERE p.current_queue_entry_id=e.id);

-- name: DeleteClosedParties :execrows
-- Invite rows cascade only after all roster and matchmaking references are gone.
DELETE FROM parties p
WHERE p.state='closed'
  AND p.closed_at < now() - sqlc.arg(retention)::interval
  AND p.current_queue_entry_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM party_members m WHERE m.party_id=p.id)
  AND NOT EXISTS (SELECT 1 FROM matchmaking_entries e WHERE e.party_id=p.id)
  AND NOT EXISTS (SELECT 1 FROM matchmaking_tickets t WHERE t.party_id=p.id);

-- name: GetMatchmakingTicketForTrace :one
-- Diagnostic read by primary key, scoped to one project.
SELECT id, party_id, player_id, fleet_id, region, game_mode,
       octet_length(attributes::text)::int AS attributes_bytes,
       status::text AS status, mode, min_count, max_count, count_multiple,
       allow_cross_region, query, string_properties, numeric_properties,
       created_at, matched_at, expires_at, failure_reason,
       (claim_id IS NOT NULL)::bool AS claimed
FROM matchmaking_tickets
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id);

-- name: CountQueuedTicketsLike :one
-- Queued, unclaimed, unexpired tickets in the same bucket as a ticket. Uses
-- matchmaking_tickets_queued_idx.
SELECT count(*)::bigint
FROM matchmaking_tickets
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND mode = sqlc.arg(mode)
  AND fleet_id IS NOT DISTINCT FROM sqlc.narg(fleet_id)::bigint
  AND region = sqlc.arg(region)
  AND game_mode = sqlc.arg(game_mode)
  AND status = 'queued'
  AND claim_id IS NULL
  AND (expires_at IS NULL OR expires_at > now());
