-- Rename the plugin:agones allocations back to agones, in the same batches as
-- the up migration. This also renames the rows that the new release wrote, so
-- that no allocation keeps the name plugin:agones. This down migration exists
-- for development and for the migration tests. It is not a way back to an
-- earlier release. The release floor that 0096 raised to 98 stays. After
-- this file the version is 96, so a release that stops at 95 or before
-- refuses to start.
DO $$
DECLARE
    batch CONSTANT bigint := 10000;
    lo bigint;
    hi bigint;
BEGIN
    PERFORM set_config('row_security', 'off', true);
    SELECT min(id), max(id) INTO lo, hi FROM game_server_allocations;
    IF lo IS NULL THEN
        RETURN;
    END IF;
    WHILE lo <= hi LOOP
        PERFORM set_config('row_security', 'off', true);
        UPDATE game_server_allocations SET backend = 'agones'
        WHERE id >= lo AND id < lo + batch AND backend = 'plugin:agones';
        COMMIT;
        lo := lo + batch;
    END LOOP;
    PERFORM set_config('row_security', 'off', true);
    UPDATE game_server_allocations SET backend = 'agones'
    WHERE id > hi AND backend = 'plugin:agones';
END $$;
