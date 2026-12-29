-- name: PutStorageObject :one
-- Upsert; bumps version. A new object starts at the time in microseconds, not
-- at 1, so a version from before a delete never matches the object that comes
-- after it. The value stays below 2^53, the limit of a JSON number.
INSERT INTO storage_objects (
    tenant_id, project_id, owner_user_id, key, value, version, updated_at
)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    $1, $2, $3, $4, (extract(epoch FROM clock_timestamp()) * 1000000)::bigint, now()
)
ON CONFLICT (tenant_id, project_id, owner_user_id, key)
    WHERE deleted_at IS NULL
DO UPDATE SET value      = EXCLUDED.value,
              version    = storage_objects.version + 1,
              updated_at = now()
RETURNING id, version, updated_at;

-- name: PutStorageObjectIfMatch :one
-- Optimistic concurrency variant — only updates if the row's current
-- version matches expected. RETURNING NULL row on mismatch.
UPDATE storage_objects
SET value      = $5,
    version    = version + 1,
    updated_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND owner_user_id = $2
  AND key = $3
  AND version = $4
  AND deleted_at IS NULL
RETURNING id, version, updated_at;

-- name: GetStorageObject :one
SELECT id, value, version, updated_at
FROM storage_objects
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND owner_user_id = $2
  AND key = $3
  AND deleted_at IS NULL;

-- name: DeleteStorageObject :one
-- Removes the row and returns the freed bytes of the value (octet_length(value::text))
-- so the caller can decrement the tenant storage counter in the same tx.
-- Returns no rows when the object is already absent (delete is idempotent).
DELETE FROM storage_objects
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = $1
  AND owner_user_id = $2
  AND key = $3
  AND deleted_at IS NULL
RETURNING octet_length(value::text)::bigint AS freed_bytes;

-- name: LockStorageObjectForWrite :exec
-- Transaction-scoped advisory lock serializing concurrent writes (put/delete)
-- to a single storage object so the read-modify-write of the tenant byte
-- counter can't be raced past. Released on commit/rollback.
SELECT pg_advisory_xact_lock(hashtextextended(
    current_setting('app.tenant_id', true) || ':' ||
    sqlc.arg('project_id')::bigint::text || ':' ||
    sqlc.arg('owner_user_id')::bigint::text || ':' ||
    sqlc.arg('key')::text, 0));

-- name: StorageUsageForWrite :one
-- One-shot inputs for the pre-write storage-quota check: the tenant's current
-- metered total, the existing value's size (0 if new), and the incoming
-- value's size — all measured as octet_length(value::text) so they match the
-- counter maintained by ApplyTenantStorageDelta. With keys_counted false, the
-- caller runs CountStoredKeys first. Runs in the write tx
-- (app.tenant_id set), serialized per object by LockStorageObjectForWrite.
SELECT
    COALESCE((SELECT total_bytes FROM tenant_storage_usage
              WHERE tenant_id = current_setting('app.tenant_id', true)::bigint), 0)::bigint AS total_bytes,
    NOT EXISTS (SELECT 1 FROM tenant_storage_usage
                WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
                  AND keys_counted_at IS DISTINCT FROM updated_at) AS keys_counted,
    COALESCE((SELECT octet_length(value::text) FROM storage_objects
              WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
                AND project_id = $1 AND owner_user_id = $2 AND key = $3
                AND deleted_at IS NULL), 0)::bigint AS old_bytes,
    octet_length(sqlc.arg(new_value)::jsonb::text)::bigint AS new_bytes;

-- name: CountStoredKeys :one
-- Counts the keys of the stored objects again, after a server of a release that
-- does not count them wrote last. Returns the new total. The caller holds the
-- tenant row, so no other write changes the objects.
UPDATE tenant_storage_usage u
SET total_bytes = GREATEST(0, u.total_bytes - u.key_bytes + k.bytes),
    key_bytes = k.bytes,
    keys_counted_at = now(),
    updated_at = now()
FROM (SELECT COALESCE(SUM(octet_length(key)), 0)::bigint AS bytes FROM storage_objects
      WHERE tenant_id = current_setting('app.tenant_id', true)::bigint AND deleted_at IS NULL) k
WHERE u.tenant_id = current_setting('app.tenant_id', true)::bigint
RETURNING u.total_bytes;

-- name: ApplyTenantStorageDelta :exec
-- Adjust the current tenant's storage counter by the bytes of the values and
-- of the keys (negative on delete/shrink), clamped at zero. Without a current
-- count of the keys, the key bytes wait for CountStoredKeys. Called in the write tx after a successful
-- object write so the counter stays in lockstep. Runs in tenant context.
INSERT INTO tenant_storage_usage AS u (tenant_id, total_bytes, key_bytes, keys_counted_at, updated_at)
VALUES (current_setting('app.tenant_id', true)::bigint,
        GREATEST(0, sqlc.arg(value_delta)::bigint + sqlc.arg(key_delta)::bigint),
        GREATEST(0, sqlc.arg(key_delta)::bigint), now(), now())
ON CONFLICT (tenant_id) DO UPDATE
    SET total_bytes = GREATEST(0, u.total_bytes + sqlc.arg(value_delta)::bigint
            + CASE WHEN u.keys_counted_at = u.updated_at THEN sqlc.arg(key_delta)::bigint ELSE 0 END),
        key_bytes = GREATEST(0, u.key_bytes
            + CASE WHEN u.keys_counted_at = u.updated_at THEN sqlc.arg(key_delta)::bigint ELSE 0 END),
        keys_counted_at = CASE WHEN u.keys_counted_at = u.updated_at THEN now() ELSE u.keys_counted_at END,
        updated_at = now();

-- name: GetTenantStorageUsageByID :one
-- Metered storage total for a tenant by id (0 if never written). Read in a
-- bootstrap tx by the control-panel settings page for the used/limit display.
SELECT COALESCE((SELECT total_bytes FROM tenant_storage_usage
                 WHERE tenant_id = sqlc.arg(tenant_id)), 0)::bigint;

-- name: ListEnforcedTenantStorage :many
-- Name, usage, class, quota overrides, and last-notified threshold for every
-- quota-enforced tenant. Read cross-tenant by the storage-warn River job
-- (bootstrap tx).
SELECT u.tenant_id, t.name, t.tier, u.total_bytes, u.last_notified_threshold,
       (SELECT jsonb_object_agg(o.axis, o."limit")
        FROM tenant_quota_overrides o
        WHERE o.tenant_id = t.id) AS overrides
FROM tenant_storage_usage u
JOIN tenants t ON t.id = u.tenant_id
WHERE t.enforce_quotas = true
  AND t.deleted_at IS NULL;

-- name: SetTenantStorageNotifiedThreshold :exec
UPDATE tenant_storage_usage
SET last_notified_threshold = sqlc.arg(threshold)
WHERE tenant_id = sqlc.arg(tenant_id);

-- name: ListTenantAdminEmails :many
-- Verified emails of a tenant's owner/admin members, for operational notices
-- (e.g. storage-quota warnings). Read cross-tenant by background jobs.
SELECT u.email
FROM control_panel_memberships m
JOIN control_panel_users u ON u.id = m.control_panel_user_id
WHERE m.tenant_id = sqlc.arg(tenant_id)
  AND m.role IN ('owner', 'admin')
  AND u.email_verified_at IS NOT NULL
  AND u.disabled_at IS NULL
ORDER BY u.email;

-- name: ListStorageObjects :many
-- The inner query picks the page first: the size needs the whole value, so it
-- must not run for the rows after the page.
SELECT page.id, page.key, octet_length(page.value::text)::bigint AS size_bytes, page.version, page.updated_at
FROM (
    SELECT o.id, o.key, o.value, o.version, o.updated_at
    FROM storage_objects o
    WHERE o.tenant_id = current_setting('app.tenant_id', true)::bigint
      AND o.project_id = sqlc.arg(project_id)
      AND o.owner_user_id = sqlc.arg(owner_user_id)
      AND o.deleted_at IS NULL
      AND o.key LIKE CAST(sqlc.arg(key_prefix) AS text) || '%' ESCAPE '\'
      AND o.id > sqlc.arg(cursor_id)
    ORDER BY o.id ASC
    LIMIT sqlc.arg(row_limit)
) page
ORDER BY page.id ASC;

-- name: SumLiveStorageBytesForPlayers :one
-- Live (not soft-deleted) storage bytes owned by these players, measured like
-- every other storage delta. The purge subtracts it before the row cascade.
SELECT COALESCE(SUM(octet_length(value::text)), 0)::bigint AS value_bytes,
       COALESCE(SUM(octet_length(key)), 0)::bigint AS key_bytes
FROM storage_objects
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND owner_user_id = ANY(sqlc.arg(ids)::bigint[])
  AND deleted_at IS NULL;
