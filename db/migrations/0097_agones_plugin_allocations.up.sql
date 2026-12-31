-- This migration must apply after every migration with a lower number.
--
-- Rename the allocations of the Agones backend to plugin:agones (see 0096).
--
-- game_server_allocations can be large (ended rows stay for
-- FLEET_ALLOCATION_RETENTION, 30 days by default), so the rename walks the
-- table by id in batches of 10000 ids and commits after each batch. A batch
-- holds ROW EXCLUSIVE on the table, which blocks no read and no write of
-- other rows, and row locks only on the rows that it renames, until its
-- commit. The DO block is the only statement in this file, so it runs
-- outside a transaction block and its COMMIT is allowed.
--
-- The block is safe to run again after a stop in the middle, and does nothing
-- when no row matches. The last UPDATE takes the rows that were written after
-- the walk started.
--
-- After a failure in the middle, the version stays dirty at 97 and the
-- batches that committed stay renamed. Run `ggscale-server migrate force 96`,
-- then start the server again: the block runs again and finishes the work.
--
-- row_security = off in each batch: the rename must see the rows of every
-- tenant. The migration role either may bypass RLS, or the migration fails
-- loudly. A COMMIT ends the SET LOCAL, so each batch sets it again.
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
        UPDATE game_server_allocations SET backend = 'plugin:agones'
        WHERE id >= lo AND id < lo + batch AND backend = 'agones';
        COMMIT;
        lo := lo + batch;
    END LOOP;
    PERFORM set_config('row_security', 'off', true);
    UPDATE game_server_allocations SET backend = 'plugin:agones'
    WHERE id > hi AND backend = 'agones';
END $$;
