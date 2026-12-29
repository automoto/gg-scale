-- name: RefreshServerHeartbeat :execrows
UPDATE game_server_heartbeats
SET address = sqlc.arg(address), region = sqlc.arg(region), name = sqlc.arg(name),
    current_players = sqlc.arg(current_players), max_players = sqlc.arg(max_players),
    game_mode = sqlc.arg(game_mode), level = sqlc.arg(level), version = sqlc.arg(version),
    last_seen_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND fleet = sqlc.arg(fleet)
  AND agones_name = sqlc.arg(agones_name);

-- name: DeleteSilentServers :exec
-- Skips a row that another request holds: two new servers can run this at once.
DELETE FROM game_server_heartbeats
WHERE (tenant_id, project_id, fleet, agones_name) IN (
    SELECT s.tenant_id, s.project_id, s.fleet, s.agones_name
    FROM game_server_heartbeats s
    WHERE s.tenant_id = current_setting('app.tenant_id', true)::bigint
      AND s.last_seen_at < now() - sqlc.arg(ttl)::interval
    FOR UPDATE SKIP LOCKED);

-- name: AddServerHeartbeat :execrows
-- Adds nothing when the tenant has max_servers. New servers that report at the
-- same time can go over it by their number.
INSERT INTO game_server_heartbeats (tenant_id, project_id, fleet, agones_name, address, region, name,
                                    current_players, max_players, game_mode, level, version)
SELECT current_setting('app.tenant_id', true)::bigint, sqlc.arg(project_id), sqlc.arg(fleet), sqlc.arg(agones_name),
       sqlc.arg(address), sqlc.arg(region), sqlc.arg(name), sqlc.arg(current_players), sqlc.arg(max_players),
       sqlc.arg(game_mode), sqlc.arg(level), sqlc.arg(version)
WHERE (SELECT count(*) FROM game_server_heartbeats
       WHERE tenant_id = current_setting('app.tenant_id', true)::bigint) < sqlc.arg(max_servers)::bigint
ON CONFLICT (tenant_id, project_id, fleet, agones_name) DO UPDATE
SET address = EXCLUDED.address, region = EXCLUDED.region, name = EXCLUDED.name,
    current_players = EXCLUDED.current_players, max_players = EXCLUDED.max_players,
    game_mode = EXCLUDED.game_mode, level = EXCLUDED.level, version = EXCLUDED.version,
    last_seen_at = now();

-- name: ListLiveServers :many
SELECT name, address, region, current_players, max_players, game_mode, level, version
FROM game_server_heartbeats
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND fleet = sqlc.arg(fleet)
  AND last_seen_at >= now() - sqlc.arg(ttl)::interval
ORDER BY name COLLATE "C", address COLLATE "C";
