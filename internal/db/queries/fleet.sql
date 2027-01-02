-- name: CreatePendingAllocation :one
-- connection_id NULL starts the server on the platform default backend.
INSERT INTO game_server_allocations (
    tenant_id, project_id, fleet_id, backend, region, status, metadata, connection_id
)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id), sqlc.arg(fleet_id), sqlc.arg(backend), sqlc.arg(region), 'pending', sqlc.arg(metadata),
    sqlc.narg(connection_id)
)
RETURNING id, requested_at;

-- name: MarkAllocationReady :execrows
-- 0 rows = the row left 'pending' during the backend call, so the caller must
-- free the server that the call created.
UPDATE game_server_allocations
SET status      = 'ready',
    backend_ref = $2,
    address     = $3,
    ready_at    = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1
  AND status = 'pending';

-- name: MarkAllocationFailed :execrows
-- A released row stays 'shutdown'. A 'ready' row can still fail, because the
-- commit of MarkAllocationReady can succeed and report an error. may_run: a
-- server of the row can still run, so the row stays live. It then counts for the
-- limit, and the cleanup job stops the server. With may_run, a row that was
-- ended with no reference (the cleanup job ended a stale pending row while its
-- start still ran) comes back live: the start made a server after the end.
UPDATE game_server_allocations
SET status      = 'failed',
    backend_ref = CASE WHEN sqlc.arg(backend_ref)::text = '' THEN backend_ref ELSE sqlc.arg(backend_ref)::text END,
    released_at = CASE WHEN sqlc.arg(may_run)::boolean THEN NULL ELSE COALESCE(released_at, now()) END
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND (status <> 'shutdown' OR (sqlc.arg(may_run)::boolean AND backend_ref = ''));

-- name: MarkAllocationNotUsed :execrows
-- A start that the plugin did not run on the connection of the request: the
-- server can run on another cluster, which no stop reaches. The row stays
-- live and failed, and the mark keeps the cleanup job and the stop after a
-- grant removal from sending it stops. Only a platform admin ends it. A row
-- that was ended with no reference while the start ran comes back live.
UPDATE game_server_allocations
SET status      = 'failed',
    backend_ref = CASE WHEN sqlc.arg(backend_ref)::text = '' THEN backend_ref ELSE sqlc.arg(backend_ref)::text END,
    released_at = NULL,
    metadata    = metadata || '{"ggscale.dev/connection-not-used": "true"}'::jsonb
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND (status <> 'shutdown' OR backend_ref = '');

-- name: ReleaseAllocation :execrows
-- 0 rows = another release ended the row first: the caller writes no audit
-- row and no event for it.
UPDATE game_server_allocations
SET status      = 'shutdown',
    released_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1
  AND released_at IS NULL;

-- name: ReleasePendingAllocationWithoutRef :execrows
-- 0 rows = the row changed after the caller read it (MarkAllocationReady,
-- MarkAllocationFailed or another release), so the caller reads it again and
-- stops the server that a new ref names.
UPDATE game_server_allocations
SET status      = 'shutdown',
    released_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1
  AND status = 'pending'
  AND COALESCE(backend_ref, '') = '';

-- name: DeletePendingAllocationWithoutRef :exec
-- For a start that made no server. The events of the row go with it.
DELETE FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1
  AND status = 'pending'
  AND COALESCE(backend_ref, '') = '';

-- name: GetAllocation :one
-- A stop uses connection_id of the row, not the connection of the fleet now.
SELECT id, tenant_id, project_id, fleet_id, backend, backend_ref, region, address,
       status::text AS status, metadata, requested_at, ready_at, released_at, connection_id
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1;

-- name: ListAllocationsForProject :many
-- Control panel fleet list: optionally include terminal rows (shutdown/failed)
-- and paginate. include_terminal=false keeps the page focused on live
-- allocations; the UI toggles it via a query param. The columns are those of
-- GetAllocation, so a row converts to its row type.
SELECT id, tenant_id, project_id, fleet_id, backend, backend_ref, region, address,
       status::text AS status, metadata, requested_at, ready_at, released_at, connection_id
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND (sqlc.arg(include_terminal)::boolean OR released_at IS NULL)
ORDER BY id DESC
LIMIT sqlc.arg(lim)
OFFSET sqlc.arg(off);

-- name: LockProjectForAllocationCap :exec
-- Transaction-scoped advisory lock that serializes the live allocation cap
-- check and the pending insert per project. Released on commit/rollback.
SELECT pg_advisory_xact_lock(hashtextextended('fleet_live_alloc_cap', sqlc.arg('project_id')));

-- name: CountAllocationsForProject :one
SELECT count(*)::bigint
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND (sqlc.arg(include_terminal)::boolean OR released_at IS NULL);

-- name: CountLiveAllocationsOfBackend :one
-- For the limit. The rows of a backend that does not run any more cannot end,
-- so they must not stop the project for ever.
SELECT count(*)::bigint
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND backend = sqlc.arg(backend)
  AND released_at IS NULL;

-- name: CountUnreleasedAllocationsForProject :one
-- For the live limit: every row of the project that is not released, of the
-- platform default and of each connection. A row of a backend that no longer
-- runs counts too, until it is released.
SELECT count(*)::bigint
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND released_at IS NULL;

-- name: ListAllocationBackendsForTenant :many
-- Distinct backends seen across this tenant's recent allocations. Drives
-- the backends-health page so operators see which backends actually serve
-- traffic, not just the one currently configured.
SELECT backend, count(*)::bigint AS allocation_count
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
GROUP BY backend
ORDER BY backend;

-- name: InsertAllocationEvent :exec
-- Append an event for the watch stream. The trim trigger keeps history
-- bounded per allocation_id; callers can fire-and-forget.
INSERT INTO fleet_allocation_events (
    tenant_id, allocation_id, status, address, err_message
)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(allocation_id),
    sqlc.arg(status)::allocation_status,
    sqlc.arg(address),
    sqlc.arg(err_message)
);

-- name: ListAllocationEvents :many
SELECT id, allocation_id, status::text AS status, address, err_message, created_at
FROM fleet_allocation_events
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND allocation_id = sqlc.arg(allocation_id)
ORDER BY id DESC
LIMIT sqlc.arg(lim);

-- name: ListAllocationsPageForProject :many
-- Management API list: keyset on id, newest first. before_id = 0 starts at
-- the newest row.
SELECT id, fleet_id, backend, backend_ref, region, address, status::text AS status
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND (sqlc.arg(include_terminal)::boolean OR released_at IS NULL)
  AND (sqlc.arg(before_id)::bigint = 0 OR id < sqlc.arg(before_id)::bigint)
ORDER BY id DESC
LIMIT sqlc.arg(row_limit);

-- name: ListAllocationsToCheck :many
-- Rows whose server can be gone. A pending row older than stale_age (the
-- stale start age of the server plus a margin for clock difference, on the
-- database clock) belongs to a start that ended or a process that stopped.
-- Only rows of the platform default backend: the servers of a project
-- connection are listed on that connection.
SELECT id, status::text AS status, backend_ref
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND backend = sqlc.arg(backend)
  AND connection_id IS NULL
  AND released_at IS NULL
  AND (status <> 'pending' OR requested_at < now() - sqlc.arg(stale_age)::interval);

-- name: ListEndedAllocationLabels :many
-- Those of the given labels whose row has ended: their servers must not run.
-- Only rows of the platform default backend, as ListAllocationsToCheck.
SELECT id, (metadata->>'ggscale.dev/resolution-id')::text AS label
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND backend = sqlc.arg(backend)
  AND connection_id IS NULL
  AND released_at IS NOT NULL
  AND metadata->>'ggscale.dev/resolution-id' = ANY(sqlc.arg(labels)::text[]);

-- name: ListConnectionAllocationsToCheck :many
-- As ListAllocationsToCheck, for the rows of one connection. A row that the
-- plugin did not run on its connection is left out: a stop would go to a
-- server of another cluster.
SELECT id, status::text AS status, backend_ref, stop_failures
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND connection_id = sqlc.arg(connection_id)
  AND released_at IS NULL
  AND NOT metadata ? 'ggscale.dev/connection-not-used'
  AND (status <> 'pending' OR requested_at < now() - sqlc.arg(stale_age)::interval)
ORDER BY stop_failed_at NULLS FIRST, id;

-- name: ListConnectionEndedAllocationLabels :many
-- As ListEndedAllocationLabels, for the rows of one connection.
SELECT id, (metadata->>'ggscale.dev/resolution-id')::text AS label
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND connection_id = sqlc.arg(connection_id)
  AND released_at IS NOT NULL
  AND metadata->>'ggscale.dev/resolution-id' = ANY(sqlc.arg(labels)::text[]);

-- name: GetAllocationForOperatorRelease :one
-- The row of a release by a platform admin, locked until the release commits.
SELECT id, tenant_id, project_id, fleet_id, backend, backend_ref, region, address,
       status::text AS status, metadata, requested_at, ready_at, released_at, connection_id,
       stop_failures
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1
FOR UPDATE;

-- name: GetAllocationStopFailures :one
SELECT stop_failures
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1;

-- name: ReleaseAllocationByOperator :execrows
-- A platform admin confirms that the server of the row is gone.
UPDATE game_server_allocations
SET status      = 'shutdown',
    released_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = $1
  AND released_at IS NULL;

-- name: ListOperatorReleaseCandidates :many
-- For the platform admin view, in a transaction of the tenant: rows that are
-- not released and that this server may not be able to stop. The server
-- decides each row again before a release; this list only narrows it.
SELECT a.id, a.tenant_id, a.project_id, a.backend, a.backend_ref,
       a.status::text AS status, a.connection_id, a.requested_at, a.stop_failures,
       (a.metadata ? 'ggscale.dev/connection-not-used')::boolean AS not_used,
       (c.deleted_at IS NOT NULL)::boolean AS connection_deleted
FROM game_server_allocations a
LEFT JOIN fleet_connections c ON c.id = a.connection_id AND c.tenant_id = a.tenant_id
WHERE a.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND a.released_at IS NULL
  AND (
      (a.connection_id IS NULL AND NOT (a.backend = ANY(sqlc.arg(default_backends)::text[])))
      OR (a.connection_id IS NOT NULL AND NOT (a.backend = ANY(sqlc.arg(project_backends)::text[])))
      OR a.metadata ? 'ggscale.dev/connection-not-used'
      OR c.deleted_at IS NOT NULL
      OR a.stop_failures >= sqlc.arg(release_after_failed_stops)::integer)
ORDER BY a.id
LIMIT sqlc.arg(row_limit);

-- name: DeleteOldAllocations :execrows
DELETE FROM game_server_allocations
WHERE id IN (
    SELECT a.id FROM game_server_allocations a
    WHERE a.tenant_id = current_setting('app.tenant_id', true)::bigint
      AND a.released_at < now() - sqlc.arg(retention)::interval
    ORDER BY a.id
    LIMIT 5000);
