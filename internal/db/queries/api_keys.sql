-- name: GetAPIKeyByHash :one
-- Bootstrap query used by the tenant middleware to resolve a Bearer token
-- to its tenant_id + project_id + tenant tier + key_type + optional realtime
-- connection envelope. Resolving them in one authoritative query prevents a
-- second per-process cache from admitting against a stale raised or lowered
-- envelope. Runs without an app.tenant_id GUC set; the api_keys_bootstrap
-- policy in 0010 lets it
-- through. Note: this query does NOT filter by tenants table RLS because
-- tenants.id = current_setting GUC is unset at bootstrap; if/when we add
-- a bootstrap policy on tenants, the JOIN keeps working.
SELECT k.id, k.tenant_id, k.project_id, k.key_type, k.scopes, k.revoked_at, t.tier,
       (t.disabled_at IS NOT NULL)::bool AS tenant_disabled,
       COALESCE(cl.sustained, 0)::bigint AS connection_sustained,
       COALESCE(cl.ceiling, 0)::bigint AS connection_ceiling
FROM api_keys k
JOIN tenants t ON t.id = k.tenant_id
LEFT JOIN connection_limit_overrides cl ON cl.tenant_id = k.tenant_id
WHERE k.key_hash = $1;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: RevokeAPIKey :exec
UPDATE api_keys
SET revoked_at = now()
WHERE id = $1 AND tenant_id = current_setting('app.tenant_id', true)::bigint;

-- name: ListLiveAPIKeyIDs :many
-- The lifecycle sweep of open WebSockets: the keys that are not revoked. A
-- key that is missing from the result reads as revoked.
SELECT id
FROM api_keys
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND id = ANY(sqlc.arg(ids)::bigint[])
  AND revoked_at IS NULL;

-- name: CreateAPIKey :one
-- key_type is a security boundary (the token-route per-IP limiter exempts
-- secret keys), so it is an explicit parameter — never the column default.
INSERT INTO api_keys (tenant_id, project_id, key_hash, label, key_type, scopes)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, created_at;

-- name: CreateControlPanelAPIKey :one
WITH args AS (
    SELECT
        sqlc.narg(project_id)::bigint AS project_id,
        sqlc.arg(key_hash)::bytea AS key_hash,
        sqlc.arg(label)::text AS label,
        sqlc.arg(key_type)::text AS key_type,
        sqlc.arg(scopes)::text[] AS scopes
), tenant_ctx AS (
    SELECT nullif(current_setting('app.tenant_id', true), '')::bigint AS tenant_id
),
project_ctx AS (
    SELECT args.project_id
    FROM args
    WHERE args.project_id IS NULL
    UNION ALL
    SELECT p.id AS project_id
    FROM projects p, tenant_ctx t, args
    WHERE p.id = args.project_id AND p.tenant_id = t.tenant_id
)
-- The caller passes the scopes; projectadmin.CreateAPIKey always includes
-- matchmaker, a zero-config feature.
INSERT INTO api_keys (tenant_id, project_id, key_hash, label, key_type, scopes)
SELECT t.tenant_id, p.project_id, args.key_hash, nullif(trim(args.label), ''), args.key_type, args.scopes
FROM tenant_ctx t
CROSS JOIN project_ctx p
CROSS JOIN args
RETURNING id, created_at;

-- name: ListAPIKeys :many
SELECT k.id, k.project_id, p.name AS project_name, k.label, k.key_type, k.scopes, k.created_at, k.revoked_at
FROM api_keys k
LEFT JOIN projects p ON p.id = k.project_id
WHERE k.tenant_id = current_setting('app.tenant_id', true)::bigint
ORDER BY k.id DESC;

-- name: ListActiveAPIKeysPageForProject :many
-- One page of the unrevoked keys that work for a project: keys bound to it and
-- tenant-wide keys. Keyset-paginated on id, newest first. before_id 0 starts at
-- the newest key. The caller reads one row more than the page.
SELECT k.id, k.project_id, k.label, k.key_type, k.scopes, k.created_at
FROM api_keys k
WHERE k.tenant_id = current_setting('app.tenant_id', true)::bigint
  AND k.revoked_at IS NULL
  AND (k.project_id IS NULL OR k.project_id = sqlc.arg(project_id))
  AND (sqlc.arg(before_id)::bigint = 0 OR k.id < sqlc.arg(before_id)::bigint)
ORDER BY k.id DESC
LIMIT sqlc.arg(row_limit);

-- name: UpdateAPIKeyLabel :exec
UPDATE api_keys
SET label = nullif(trim(sqlc.arg(label)::text), '')
WHERE id = sqlc.arg(id) AND tenant_id = current_setting('app.tenant_id', true)::bigint;

-- name: GetAPIKeyScopes :one
SELECT scopes, project_id, revoked_at, key_type
FROM api_keys
WHERE id = $1 AND tenant_id = current_setting('app.tenant_id', true)::bigint;

-- Caller must send the matching cacheinvalidation.Notify* in the same transaction.
-- name: SetAPIKeyScopes :exec
UPDATE api_keys
SET scopes = sqlc.arg(scopes)::text[]
WHERE id = sqlc.arg(id) AND tenant_id = current_setting('app.tenant_id', true)::bigint;

-- name: CountActiveAPIKeysForProject :one
SELECT count(*)::bigint
FROM api_keys
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND revoked_at IS NULL;
