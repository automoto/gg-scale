-- name: NotifyCacheInvalidation :exec
-- Queues one cache-invalidation notification per payload. Inside a
-- transaction Postgres delivers them only on commit, so a rolled-back write
-- sends nothing.
SELECT pg_notify(sqlc.arg(channel)::text, payload)
FROM unnest(sqlc.arg(payloads)::text[]) AS payload;
