-- The conversion of sealed row data to the data key at startup. Each list
-- query selects the next batch of rows that are not in the data format yet,
-- in key order after the last key of the batch before (keyset pagination).
-- The data format starts with the byte 2; a legacy frame starts with 1 and a
-- plain Steam key with a hex character. Each write compares a SHA-256 of the
-- bytes that were read, so a row that a request changed in between is not
-- overwritten, and no old value (a plain Steam key or fleet config value) is
-- a parameter that a Postgres log can write. A fleet config is hashed as its
-- jsonb text, the bytes that the read returns. The new configs are sent as
-- text and cast to jsonb here, so that this statement also works with the
-- simple protocol of pgx, where a jsonb[] argument fails. The unnest calls
-- in one select list give the rows of the three arrays in step.

-- name: ListControlPanelTOTPToConvert :many
SELECT control_panel_user_id, secret_enc
FROM control_panel_user_totp
WHERE control_panel_user_id > @after_id
  AND substring(secret_enc FROM 1 FOR 1) <> '\x02'::bytea
ORDER BY control_panel_user_id
LIMIT @batch_size;

-- name: GetControlPanelTOTPSecrets :many
SELECT control_panel_user_id, secret_enc FROM control_panel_user_totp
WHERE control_panel_user_id = ANY(@ids::bigint[]);

-- name: ConvertControlPanelTOTPSecrets :many
UPDATE control_panel_user_totp AS t
SET secret_enc = v.new_enc
FROM (SELECT unnest(@ids::bigint[]) AS id, unnest(@old_sha256s::bytea[]) AS old_sha256, unnest(@new_encs::bytea[]) AS new_enc) AS v
WHERE t.control_panel_user_id = v.id AND sha256(t.secret_enc) = v.old_sha256
RETURNING t.control_panel_user_id;

-- name: ListPlayerAccountTOTPToConvert :many
SELECT player_account_id, secret_enc
FROM player_account_totp
WHERE (sqlc.narg('after_id')::uuid IS NULL OR player_account_id > sqlc.narg('after_id')::uuid)
  AND substring(secret_enc FROM 1 FOR 1) <> '\x02'::bytea
ORDER BY player_account_id
LIMIT @batch_size;

-- name: GetPlayerAccountTOTPSecrets :many
SELECT player_account_id, secret_enc FROM player_account_totp
WHERE player_account_id = ANY(@ids::uuid[]);

-- name: ConvertPlayerAccountTOTPSecrets :many
UPDATE player_account_totp AS t
SET secret_enc = v.new_enc
FROM (SELECT unnest(@ids::uuid[]) AS id, unnest(@old_sha256s::bytea[]) AS old_sha256, unnest(@new_encs::bytea[]) AS new_enc) AS v
WHERE t.player_account_id = v.id AND sha256(t.secret_enc) = v.old_sha256
RETURNING t.player_account_id;

-- name: ListSecretConversionTenants :many
SELECT tenant_id::bigint FROM public.secret_conversion_tenants(@after_id::bigint, @batch_size::integer) AS tenant_id;

-- name: ListProjectSteamKeysToConvert :many
SELECT id, steam_web_api_key
FROM projects
WHERE id > @after_id
  AND length(steam_web_api_key) > 0
  AND substring(steam_web_api_key FROM 1 FOR 1) <> '\x02'::bytea
ORDER BY id
LIMIT @batch_size;

-- name: GetProjectSteamKeys :many
SELECT id, steam_web_api_key FROM projects WHERE id = ANY(@ids::bigint[]);

-- name: ConvertProjectSteamKeys :many
UPDATE projects AS p
SET steam_web_api_key = v.new_key
FROM (SELECT unnest(@ids::bigint[]) AS id, unnest(@old_sha256s::bytea[]) AS old_sha256, unnest(@new_keys::bytea[]) AS new_key) AS v
WHERE p.id = v.id AND sha256(p.steam_web_api_key) = v.old_sha256
RETURNING p.id;

-- name: ListFleetConfigsToConvert :many
-- The Agones config stays plain, under the backend name of the plugin and
-- under the old name: the same rule as fleet.ConfigIsSecret. A fleet on a
-- connection is not listed: the server writes each of its values in the data
-- format for the connection, and the read refuses any other value.
SELECT id, project_id, backend, config
FROM fleets
WHERE id > @after_id
  AND connection_id IS NULL
  AND backend NOT IN ('agones', 'plugin:agones')
  AND jsonb_typeof(config) = 'object'
  AND EXISTS (SELECT 1 FROM jsonb_each_text(config) AS e WHERE e.value NOT LIKE 'ggseal2:%')
ORDER BY id
LIMIT @batch_size;

-- name: GetFleetConfigs :many
-- A fleet that moved to a connection after the list is left as it is.
SELECT id, project_id, backend, config FROM fleets WHERE id = ANY(@ids::bigint[]) AND connection_id IS NULL;

-- name: ConvertFleetConfigs :many
UPDATE fleets AS f
SET config = v.new_config
FROM (SELECT unnest(@ids::bigint[]) AS id, unnest(@old_sha256s::bytea[]) AS old_sha256, unnest(@new_configs::text[])::jsonb AS new_config) AS v
WHERE f.id = v.id AND sha256(convert_to(f.config::text, 'UTF8')) = v.old_sha256
RETURNING f.id;
