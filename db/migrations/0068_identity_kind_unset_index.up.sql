-- The players that have no stored identity_kind yet (see 0067): rows from
-- before the column, and rows that the previous release writes during a
-- rollout. The hourly backfill sweep (internal/jobs) finds its next batch
-- with this index; when every player has a kind the index is empty and the
-- sweep costs nothing. Built CONCURRENTLY so the build takes no blocking lock
-- on project_players. CONCURRENTLY cannot run inside a transaction, so this
-- migration must contain exactly one statement.
CREATE INDEX CONCURRENTLY IF NOT EXISTS project_players_identity_kind_unset_idx
    ON project_players (tenant_id, id)
    WHERE identity_kind IS NULL;
