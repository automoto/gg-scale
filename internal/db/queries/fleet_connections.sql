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
