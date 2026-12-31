-- The startup conversion of row data to the data key reads the projects
-- and fleets of each tenant in its own transaction, because both tables
-- force row level security. This function returns, with no tenant set, the
-- ids of the tenants that still have a Steam key or a plugin fleet config
-- value that is not in the data format, and nothing else. A start with
-- nothing left to convert then makes one query, not one per tenant.
--
-- The config of the Agones plugin (backend 'plugin:agones', the name that
-- the rename of the Agones fleets gives) stays plain and is never converted.
-- The server keeps the same rule in fleet.AgonesBackend. CREATE OR REPLACE
-- keeps the owner and the grants of the function; the owner must stay the
-- role of the migrations, which bypasses row level security.
CREATE OR REPLACE FUNCTION public.secret_conversion_tenants(after_id bigint, max_rows integer) RETURNS SETOF bigint
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
    AS $$
    SELECT t.tenant_id
    FROM (
        SELECT tenant_id FROM projects
        WHERE length(steam_web_api_key) > 0
          AND substring(steam_web_api_key FROM 1 FOR 1) <> '\x02'::bytea
        UNION
        SELECT tenant_id FROM fleets
        WHERE backend <> 'plugin:agones'
          AND jsonb_typeof(config) = 'object'
          AND EXISTS (SELECT 1 FROM jsonb_each_text(config) AS e WHERE e.value NOT LIKE 'ggseal2:%')
    ) AS t
    WHERE t.tenant_id > after_id
    ORDER BY t.tenant_id
    LIMIT max_rows;
$$;

REVOKE ALL ON FUNCTION public.secret_conversion_tenants(bigint, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.secret_conversion_tenants(bigint, integer) TO ggscale_app;
