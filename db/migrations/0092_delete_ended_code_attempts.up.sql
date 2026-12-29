-- The application role reaches party_code_ip_attempts only through functions.
CREATE FUNCTION delete_ended_party_code_ip_attempts(ended_before timestamptz) RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = public, pg_temp AS $$
    WITH ended AS (
        DELETE FROM party_code_ip_attempts
        WHERE window_start < ended_before
          AND (blocked_until IS NULL OR blocked_until < ended_before)
        RETURNING 1
    )
    SELECT count(*) FROM ended
$$;
REVOKE ALL ON FUNCTION delete_ended_party_code_ip_attempts(timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delete_ended_party_code_ip_attempts(timestamptz) TO ggscale_app;
