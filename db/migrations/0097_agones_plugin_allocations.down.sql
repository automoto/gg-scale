-- Rename the plugin:agones allocations back to agones, in the same batches as
-- the up migration. This also renames the rows that the new release wrote, so
-- that no allocation keeps the name plugin:agones. This is not a rollback
-- to the previous release: only a restore of a database backup goes back
-- (see 0096).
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
