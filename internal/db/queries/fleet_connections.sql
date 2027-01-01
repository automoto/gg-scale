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
          health_class, health_checked_at, created_at, updated_at, deleted_at;

-- name: GetFleetConnection :one
-- A live connection of one project. A row of another project is not found.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, created_at, updated_at, deleted_at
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
       health_class, health_checked_at, created_at, updated_at, deleted_at
FROM fleet_connections
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id);

-- name: ListFleetConnections :many
-- The live connections of one project, by name.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, created_at, updated_at, deleted_at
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

-- name: LockFleetConnectionForChange :one
-- A live connection of one project, locked for a change or a delete. The
-- caller holds the project lock first, as a start does.
SELECT id, tenant_id, project_id, name, plugin, settings, credentials, version, locked_version,
       health_class, health_checked_at, created_at, updated_at, deleted_at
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
       health_class, health_checked_at, created_at, updated_at, deleted_at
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
          health_class, health_checked_at, created_at, updated_at, deleted_at;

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
          health_class, health_checked_at, created_at, updated_at, deleted_at;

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
-- The live connections of the tenant that have a row that is not released,
-- oldest health check first, so a run that is cut off continues with the
-- others next time.
SELECT c.id, c.project_id
FROM fleet_connections c
WHERE c.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND c.deleted_at IS NULL
  AND EXISTS (
      SELECT 1 FROM game_server_allocations a
      WHERE a.tenant_id = c.tenant_id
        AND a.connection_id = c.id
        AND a.released_at IS NULL)
ORDER BY c.health_checked_at NULLS FIRST, c.id;

-- name: ListTenantsWithConnectionAllocations :many
-- Bootstrap read across tenants: the tenants with a row on a connection that
-- is not released.
SELECT DISTINCT tenant_id
FROM game_server_allocations
WHERE connection_id IS NOT NULL
  AND released_at IS NULL
ORDER BY tenant_id;

-- name: ListProjectsWithConnectionAllocations :many
SELECT DISTINCT project_id
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND connection_id IS NOT NULL
  AND released_at IS NULL
ORDER BY project_id;

-- name: ListConnectionAllocationsOfProject :many
-- The rows on a connection of one project whose server can run, for the stop
-- after a grant removal. A row that the plugin did not run on its connection
-- is left out: no stop can reach its server.
SELECT id, backend_ref
FROM game_server_allocations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND connection_id IS NOT NULL
  AND released_at IS NULL
  AND NOT metadata ? 'ggscale.dev/connection-not-used'
ORDER BY id;

-- name: ListConnectionsToProbe :many
-- Bootstrap read across tenants: live connections whose health is older than
-- five minutes or not known, oldest first.
SELECT id, tenant_id, project_id
FROM fleet_connections
WHERE deleted_at IS NULL
  AND (health_checked_at IS NULL OR health_checked_at < now() - interval '5 minutes')
ORDER BY health_checked_at NULLS FIRST, id
LIMIT sqlc.arg(row_limit);
