-- name: CreateRelayNode :one
INSERT INTO relay_nodes (region, turn_urls, lifecycle_url, weight)
VALUES (sqlc.arg(region), sqlc.arg(turn_urls)::text[], sqlc.arg(lifecycle_url), sqlc.arg(weight))
RETURNING *;

-- name: SetRelayNodeWeight :one
-- No row for an unknown or retired node.
UPDATE relay_nodes
SET weight = sqlc.arg(weight),
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND state = 'known'
RETURNING *;

-- name: ListRelayNodes :many
-- eligible uses the same rule and clock as ListEligibleRelayNodes, so the
-- admin list agrees with what credentials serve.
SELECT sqlc.embed(relay_nodes),
       (state = 'known'
        AND last_probe_ok
        AND last_lifecycle_state = 'active'
        AND last_probe_at > now() - make_interval(secs => sqlc.arg(max_age_seconds)::double precision))::boolean AS eligible
FROM relay_nodes
ORDER BY id;

-- name: ListKnownRelayNodes :many
SELECT *
FROM relay_nodes
WHERE state = 'known'
ORDER BY id;

-- name: RetireRelayNode :one
-- Retiring is idempotent and keeps the row. A retired node is never probed
-- or advertised again. Its players must move too, so a retire starts the drain
-- window when no probe saw a drain.
UPDATE relay_nodes
SET state = 'retired',
    draining_since = CASE WHEN state = 'retired' THEN draining_since ELSE COALESCE(draining_since, now()) END,
    updated_at = CASE WHEN state = 'retired' THEN updated_at ELSE now() END
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: RecordRelayNodeProbe :one
-- Stores what the probe read and returns the previous probe result, read under
-- a row lock, so concurrent probers each see the result the other wrote and a
-- change is logged once. No row when the node was retired since it was listed.
-- A probe that read no state keeps the last known one and the start of the
-- drain, so one failed probe does not hide a drain.
-- last_probe_ok tells if the state is current.
WITH prev AS (
    SELECT n.id, n.last_probe_at, n.last_probe_ok, n.last_probe_error
    FROM relay_nodes AS n
    WHERE n.id = sqlc.arg(node_id)
      AND n.state = 'known'
    FOR UPDATE
)
UPDATE relay_nodes AS r
SET last_probe_at = now(),
    last_probe_ok = sqlc.arg(ok),
    last_probe_error = sqlc.narg(probe_error),
    last_lifecycle_state = COALESCE(sqlc.narg(lifecycle_state), r.last_lifecycle_state),
    last_active_allocations = sqlc.narg(active_allocations),
    draining_since = CASE
        WHEN COALESCE(sqlc.narg(lifecycle_state), r.last_lifecycle_state) = 'draining' THEN COALESCE(r.draining_since, now())
    END,
    updated_at = now()
FROM prev
WHERE r.id = prev.id
RETURNING prev.last_probe_at AS prev_probe_at,
          prev.last_probe_ok AS prev_probe_ok,
          prev.last_probe_error AS prev_probe_error;

-- name: ListEligibleRelayNodes :many
-- Eligible: known, last probe succeeded, reported active, and probed within
-- the freshness window.
SELECT *
FROM relay_nodes
WHERE state = 'known'
  AND last_probe_ok
  AND last_lifecycle_state = 'active'
  AND last_probe_at > now() - make_interval(secs => sqlc.arg(max_age_seconds)::double precision)
ORDER BY id;

-- name: RelayNodeDraining :one
-- True when a node that started to drain inside the window lists the TURN URL.
-- The window ends the free moves off a relay that is gone and that nobody
-- retired. A URL that a node in service has does not count: the address was
-- registered again.
SELECT EXISTS (SELECT 1 FROM relay_nodes n
  WHERE n.draining_since > now() - make_interval(secs => sqlc.arg(window_seconds)::double precision)
    AND sqlc.arg(turn_url)::text = ANY(n.turn_urls)
    AND NOT EXISTS (SELECT 1 FROM relay_nodes k
      WHERE k.state = 'known' AND k.draining_since IS NULL AND k.turn_urls && n.turn_urls));

-- name: ClaimRelayDrainNotices :many
-- The nodes whose drain notice is due: they started to drain inside the
-- window, and the last notice of this drain is older than the interval. The
-- notice goes out again and again, because a send can fail and a player can
-- connect later. The update claims it, so one API server sends it.
UPDATE relay_nodes AS n
SET drain_notified_at = now()
WHERE n.draining_since > now() - make_interval(secs => sqlc.arg(window_seconds)::double precision)
  AND (n.drain_notified_at IS NULL
    OR n.drain_notified_at < GREATEST(n.draining_since, now() - make_interval(secs => sqlc.arg(interval_seconds)::double precision)))
  AND NOT EXISTS (SELECT 1 FROM relay_nodes k
    WHERE k.state = 'known' AND k.draining_since IS NULL AND k.turn_urls && n.turn_urls)
RETURNING *;
