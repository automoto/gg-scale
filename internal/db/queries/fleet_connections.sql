-- Fleet backend connections of a project: a plugin name, plain settings and
-- sealed credentials. Each credential value is sealed for the id of its row,
-- so the id is taken before the insert, in the same transaction.

-- name: NextFleetConnectionID :one
-- A failed create leaves a gap in the sequence.
SELECT nextval('public.fleet_connections_id_seq')::bigint AS id;

-- name: CreateFleetConnection :one
-- The row is taken from the live project of the tenant, so no connection is
-- stored for a project of another tenant or a deleted project: such an
-- insert returns no row.
INSERT INTO fleet_connections (
    id, tenant_id, project_id, name, plugin, settings, credentials
)
SELECT sqlc.arg(id), p.tenant_id, p.id, sqlc.arg(name), sqlc.arg(plugin), sqlc.arg(settings), sqlc.arg(credentials)
FROM projects p
WHERE p.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND p.id = sqlc.arg(project_id)
  AND p.deleted_at IS NULL
RETURNING id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
          health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at;

-- name: GetFleetConnection :one
-- A live connection of one project. A row of another project is not found.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at
FROM fleet_connections
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL;

-- name: GetFleetConnectionForStop :one
-- A connection of one project, also when it is deleted: a stop uses the
-- connection of its allocation row. The caller refuses a deleted row, whose
-- credentials are gone.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at
FROM fleet_connections
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id);

-- name: ListFleetConnections :many
-- The live connections of one project, by name.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at
FROM fleet_connections
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND deleted_at IS NULL
ORDER BY name, id;

-- name: CountLiveFleetConnections :one
-- For FLEET_MAX_CONNECTIONS_PER_PROJECT. The caller holds the project lock.
SELECT count(*)::bigint
FROM fleet_connections
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND deleted_at IS NULL;

-- name: FleetConnectionNameTaken :one
-- True when a live connection of the project other than except_id has the
-- name. Read before the connection test; the unique index still decides.
SELECT EXISTS (
    SELECT 1 FROM fleet_connections
    WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
      AND project_id = sqlc.arg(project_id)
      AND name = sqlc.arg(name)
      AND id <> sqlc.arg(except_id)
      AND deleted_at IS NULL
)::bool;

-- name: LockFleetConnectionForChange :one
-- A live connection of one project, locked for a change or a delete. The
-- caller holds the project lock first, as a start does.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at
FROM fleet_connections
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL
FOR UPDATE;

-- name: GetFleetConnectionForShare :one
-- A live connection of one project, for a fleet write that points to it. The
-- share lock waits for a delete in progress; after the delete commits, the
-- row is deleted and this read returns no row.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at
FROM fleet_connections
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL
FOR SHARE;

-- name: CountUnreleasedAllocationsForConnection :one
-- Every row of the connection whose server can still run: not released, a
-- failed row that may run included.
SELECT count(*)::bigint
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND connection_id = sqlc.arg(connection_id)
  AND released_at IS NULL;

-- name: CountLiveFleetsOnConnection :one
SELECT count(*)::bigint
FROM fleets
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND connection_id = sqlc.arg(connection_id)
  AND deleted_at IS NULL;

-- name: UpdateFleetConnection :one
-- A change of a locked connection. locked_changed: a field that is locked
-- while servers run changed, so a start that read the old values refuses.
UPDATE fleet_connections
SET name           = sqlc.arg(name),
    settings       = sqlc.arg(settings),
    credentials    = sqlc.arg(credentials),
    version        = version + 1,
    locked_version = locked_version + CASE WHEN sqlc.arg(locked_changed)::boolean THEN 1 ELSE 0 END,
    updated_at     = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL
RETURNING id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
          health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at;

-- name: SoftDeleteFleetConnection :one
-- The row stays for the allocation rows that name it; its credentials go.
UPDATE fleet_connections
SET deleted_at  = now(),
    credentials = '{}',
    version     = version + 1,
    locked_version = locked_version + 1,
    updated_at  = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL
RETURNING id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
          health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at;

-- name: SetFleetConnectionHealth :execrows
-- The result of a probe or test of the version that it ran on. 0 rows: the
-- connection changed or was deleted since, and the result is dropped.
UPDATE fleet_connections
SET health_class      = sqlc.arg(health_class),
    health_checked_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND version = sqlc.arg(version)
  AND deleted_at IS NULL;

-- name: ListConnectionsWithLiveAllocations :many
-- The live connections of the tenant that have a row that is not released.
-- The job orders them by its own last attempt.
SELECT c.id, c.project_id
FROM fleet_connections c
WHERE c.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND c.deleted_at IS NULL
  AND EXISTS (
      SELECT 1 FROM game_server_allocations a
      WHERE a.tenant_id = c.tenant_id
        AND a.connection_id = c.id
        AND a.released_at IS NULL)
ORDER BY c.id;

-- name: IsLiveProjectOfTenant :one
SELECT EXISTS (
    SELECT 1 FROM projects
    WHERE id = sqlc.arg(project_id)
      AND tenant_id = current_setting('app.tenant_id', true)::bigint
      AND deleted_at IS NULL)::boolean AS live;

-- name: ListProjectsWithConnectionAllocations :many
SELECT DISTINCT project_id
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND connection_id IS NOT NULL
  AND released_at IS NULL
ORDER BY project_id;

-- name: ListConnectionAllocationsOfProject :many
-- The rows on a connection of one project whose server can run, for the stop
-- after a grant removal: each row that is not released, a failed start that
-- may run with no reference included, and a pending row only when its start
-- is stale (the start of a live host is still in progress). A row that the
-- plugin did not run on its connection is left out: no stop can reach its
-- server. The row that failed least recently comes first.
SELECT id, connection_id, backend_ref, stop_failures
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND connection_id IS NOT NULL
  AND released_at IS NULL
  AND NOT metadata ? 'ggscale.dev/connection-not-used'
  AND (status <> 'pending' OR requested_at < now() - sqlc.arg(stale_age)::interval)
ORDER BY stop_failed_at NULLS FIRST, id;

-- name: RecordAllocationStopFailure :one
-- A job stop of the row reached the plugin and failed.
UPDATE game_server_allocations
SET stop_failures = stop_failures + 1,
    stop_failed_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND released_at IS NULL
RETURNING stop_failures;

-- name: RecordAllocationCallFailure :exec
-- A job state call of the row reached the plugin and failed. No count: only
-- the order of the rows of the connection changes.
UPDATE game_server_allocations
SET stop_failed_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id)
  AND released_at IS NULL;

-- name: ResetConnectionStopFailures :exec
-- An owner saved the connection again with a test that passed: the count of
-- failed stops of its live rows starts again from 0.
UPDATE game_server_allocations
SET stop_failures = 0,
    stop_failed_at = NULL
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND connection_id = sqlc.arg(connection_id)
  AND released_at IS NULL
  AND stop_failures > 0;

-- name: ListConnectionTurns :many
-- The place of each live connection of the tenant in one part (stop,
-- reconcile or probe) of the connection work of the cleanup job: failed_at
-- is the last failed call of that part within failure_memory (NULL: no
-- recent failure), attempted_at the start of the last job call.
WITH turns AS (
    SELECT id, job_attempted_at,
           CASE sqlc.arg(part)::text
               WHEN 'stop' THEN job_stop_failed_at
               WHEN 'reconcile' THEN job_reconcile_failed_at
               WHEN 'probe' THEN job_probe_failed_at
           END AS part_failed_at
    FROM fleet_connections
    WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
      AND deleted_at IS NULL
)
SELECT id,
       CASE WHEN part_failed_at > now() - sqlc.arg(failure_memory)::interval
            THEN part_failed_at
       END::timestamptz AS failed_at,
       job_attempted_at AS attempted_at
FROM turns
WHERE job_attempted_at IS NOT NULL OR part_failed_at IS NOT NULL;

-- name: MarkConnectionJobAttempt :exec
-- The job starts a call on the connection. No version change: the values of
-- the connection stay as they are.
UPDATE fleet_connections
SET job_attempted_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id);

-- name: RecordConnectionJobResult :exec
-- The result of the calls of one part (stop, reconcile or probe) on the
-- connection: a failure sets the time of that part, a call that worked sets
-- it back to NULL. The other parts keep theirs.
UPDATE fleet_connections
SET job_stop_failed_at = CASE WHEN sqlc.arg(part)::text = 'stop'
        THEN CASE WHEN sqlc.arg(failed)::boolean THEN now() END ELSE job_stop_failed_at END,
    job_reconcile_failed_at = CASE WHEN sqlc.arg(part)::text = 'reconcile'
        THEN CASE WHEN sqlc.arg(failed)::boolean THEN now() END ELSE job_reconcile_failed_at END,
    job_probe_failed_at = CASE WHEN sqlc.arg(part)::text = 'probe'
        THEN CASE WHEN sqlc.arg(failed)::boolean THEN now() END ELSE job_probe_failed_at END
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = sqlc.arg(id);

-- name: ListLiveConnectionsWithRows :many
-- The live connections of the tenant with a row that is not released, for
-- the admin view of the rows that this server cannot stop.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, job_attempted_at, job_stop_failed_at, job_reconcile_failed_at,
       job_probe_failed_at, created_at, updated_at, deleted_at
FROM fleet_connections c
WHERE c.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND c.deleted_at IS NULL
  AND EXISTS (
      SELECT 1 FROM game_server_allocations a
      WHERE a.tenant_id = c.tenant_id
        AND a.connection_id = c.id
        AND a.released_at IS NULL)
ORDER BY c.id;

-- name: ListLiveAllocationsOnConnections :many
SELECT id, tenant_id, project_id, backend, backend_ref, status::text AS status,
       connection_id, requested_at, stop_failures
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND connection_id = ANY(sqlc.arg(connection_ids)::bigint[])
  AND released_at IS NULL
ORDER BY id
LIMIT sqlc.arg(row_limit);

-- name: ListConnectionsToProbe :many
-- The live connections of the tenant whose health is older than
-- FLEET_CONNECTION_PROBE_AGE or not known, oldest first.
SELECT id, tenant_id, project_id, health_checked_at
FROM fleet_connections
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND deleted_at IS NULL
  AND (health_checked_at IS NULL OR health_checked_at < sqlc.arg(checked_before)::timestamptz)
ORDER BY health_checked_at NULLS FIRST, id
LIMIT sqlc.arg(row_limit);
