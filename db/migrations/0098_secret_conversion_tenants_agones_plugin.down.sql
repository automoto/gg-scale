-- Puts back the function as it was before: it skips the fleets with the
-- backend 'agones'. CREATE OR REPLACE keeps the owner and the grants. The
-- release floor stays at 98, as the down of the sealed server_secrets keeps
-- its floor: a build that bundles fewer migrations still must not start.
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
        WHERE backend <> 'agones'
          AND jsonb_typeof(config) = 'object'
          AND EXISTS (SELECT 1 FROM jsonb_each_text(config) AS e WHERE e.value NOT LIKE 'ggseal2:%')
    ) AS t
    WHERE t.tenant_id > after_id
    ORDER BY t.tenant_id
    LIMIT max_rows;
$$;

REVOKE ALL ON FUNCTION public.secret_conversion_tenants(bigint, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.secret_conversion_tenants(bigint, integer) TO ggscale_app;
