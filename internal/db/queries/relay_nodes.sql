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
-- window when the node does not drain now.
UPDATE relay_nodes
SET state = 'retired',
    draining_since = CASE
        WHEN state = 'retired' THEN draining_since
        WHEN last_lifecycle_state IN ('draining', 'stopping') THEN COALESCE(draining_since, now())
        ELSE now()
    END,
    updated_at = CASE WHEN state = 'retired' THEN updated_at ELSE now() END
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: RecordRelayNodeProbe :one
-- Stores what the probe read and returns the previous probe result, read under
-- a row lock, so concurrent probers each see the result the other wrote and a
-- change is logged once. No row when the node was retired since it was listed.
-- A probe that read no state keeps the last known one, so one failed probe does
-- not hide a drain. draining_since stays when the node is active again, because
-- the players of that drain still move for free. A new drain sets it again.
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
        WHEN sqlc.narg(lifecycle_state) IN ('draining', 'stopping')
            AND (r.draining_since IS NULL OR r.last_lifecycle_state IN ('starting', 'active')) THEN now()
        ELSE r.draining_since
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
-- retired. The move stays free when the relay is back or its URL is registered
-- again: the players were told to move.
SELECT EXISTS (SELECT 1 FROM relay_nodes
  WHERE draining_since > now() - make_interval(secs => sqlc.arg(window_seconds)::double precision)
    AND sqlc.arg(turn_url)::text = ANY(turn_urls));

-- name: ClaimRelayDrainNotices :many
-- The nodes whose drain notice is due: they started to drain inside the
-- window, and the last notice of this drain is older than the interval. The
-- notice goes out again and again, because a send can fail and a player can
-- connect later. The update claims it, so one API server sends it. It stops when
-- the relay is active again. A new node with the same lifecycle URL takes over
-- with its first answer.
UPDATE relay_nodes AS n
SET drain_notified_at = now()
WHERE n.draining_since > now() - make_interval(secs => sqlc.arg(window_seconds)::double precision)
  AND (n.drain_notified_at IS NULL
    OR n.drain_notified_at < GREATEST(n.draining_since, now() - make_interval(secs => sqlc.arg(interval_seconds)::double precision)))
  AND CASE n.state
    WHEN 'known' THEN n.last_lifecycle_state IN ('draining', 'stopping')
    ELSE NOT EXISTS (SELECT 1 FROM relay_nodes k
      WHERE k.state = 'known' AND k.lifecycle_url = n.lifecycle_url
        AND k.last_lifecycle_state IN ('active', 'draining', 'stopping'))
  END
RETURNING *;
