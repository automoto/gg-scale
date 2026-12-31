package rbac

const defaultPolicyCSV = `
p, role:platform_owner, *, *, *
p, role:platform_admin, *, tenant, read
p, role:platform_admin, *, control_panel_user, read
p, role:platform_admin, *, control_panel_user, disable
p, role:platform_admin, *, platform:plugins, read
p, role:platform_admin, *, tenant, manage
p, role:platform_admin, *, project, manage
p, role:platform_admin, *, project, read
p, role:platform_admin, *, project:*:players, *
p, role:platform_admin, *, project:*:config, *
p, role:platform_admin, *, project:*:fleet, *
p, role:platform_admin, *, project:*:fleet_connection, *
p, role:platform_admin, *, project:*:allocation, *
p, role:platform_admin, *, project:*:matchmaker, *
p, role:platform_admin, *, project:*:relay, *
p, role:platform_admin, *, project:*:matchmaking:dedicated, *
p, role:platform_admin, *, project:*:leaderboard, manage
p, role:platform_admin, *, api_key:*, manage
p, role:platform_admin, *, custom_token, manage
p, role:platform_admin, *, team, manage
p, role:platform_admin, *, audit, read
p, role:platform_support, *, tenant, read
p, role:platform_support, *, control_panel_user, read

p, role:tenant_owner, *, tenant, manage
p, role:tenant_owner, *, project, manage
p, role:tenant_owner, *, project:*:players, *
p, role:tenant_owner, *, project:*:config, *
p, role:tenant_owner, *, project:*:fleet, *
p, role:tenant_owner, *, project:*:fleet_connection, *
p, role:tenant_owner, *, project:*:allocation, *
p, role:tenant_owner, *, project:*:matchmaker, *
p, role:tenant_owner, *, project:*:relay, *
p, role:tenant_owner, *, project:*:matchmaking:dedicated, *
p, role:tenant_owner, *, project:*:leaderboard, manage
p, role:tenant_owner, *, api_key:*, manage
p, role:tenant_owner, *, custom_token, manage
p, role:tenant_owner, *, team, manage
p, role:tenant_owner, *, audit, read

p, role:tenant_admin, *, project, manage
p, role:tenant_admin, *, project:*:players, manage
p, role:tenant_admin, *, project:*:leaderboard, manage
p, role:tenant_admin, *, project:*:config, update
p, role:tenant_admin, *, project:*:matchmaker, read
p, role:tenant_admin, *, api_key:publishable, manage
p, role:tenant_admin, *, api_key:secret, manage
p, role:tenant_admin, *, custom_token, manage
p, role:tenant_admin, *, audit, read

p, role:security_admin, *, api_key:secret, manage
p, role:security_admin, *, custom_token, manage
p, role:security_admin, *, audit, read
p, role:security_admin, *, feature_request, create

p, role:developer, *, project, read
p, role:developer, *, project:*:config, update
p, role:developer, *, project:*:players, read

p, role:support, *, project:*:players, read
p, role:support, *, project:*:players, invite
p, role:support, *, project:*:players, disable

p, role:analyst, *, project, read
p, role:analyst, *, project:*:players, read
p, role:analyst, *, project:*:allocation, read
p, role:analyst, *, project:*:matchmaker, read

p, role:fleet_operator, *, project:*:fleet, read
p, role:fleet_operator, *, project:*:fleet, manage
p, role:fleet_operator, *, project:*:fleet_connection, read
p, role:fleet_operator, *, project:*:allocation, read
p, role:fleet_operator, *, project:*:allocation, allocate
p, role:fleet_operator, *, project:*:allocation, deallocate
p, role:fleet_operator, *, project:*:matchmaker, read

p, role:player_standard, *, profile, read
p, role:player_standard, *, profile, update
p, role:player_standard, *, storage, manage
p, role:player_standard, *, friends, manage
p, role:player_standard, *, leaderboard, read
p, role:player_standard, *, realtime, connect
p, role:player_standard, *, project:*:relay, issue_credentials
p, role:player_standard, *, project:*:matchmaking:dedicated, create_ticket

p, role:player_verified, *, profile, read
p, role:player_verified, *, profile, update
p, role:player_verified, *, storage, manage
p, role:player_verified, *, friends, manage
p, role:player_verified, *, leaderboard, read
p, role:player_verified, *, realtime, connect

p, role:api_client, *, auth, create
p, role:api_client, *, profile, read

p, role:api_server, *, player, verify
p, role:api_server, *, leaderboard, submit
p, role:api_server, *, storage, manage

p, role:api_fleet_runtime, *, player, verify
p, role:api_fleet_runtime, *, project:*:allocation, read
p, role:api_fleet_runtime, *, project:*:allocation, update
`
