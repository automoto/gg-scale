-- DROP INDEX CONCURRENTLY also cannot run inside a transaction.
DROP INDEX CONCURRENTLY IF EXISTS project_players_identity_kind_unset_idx;
