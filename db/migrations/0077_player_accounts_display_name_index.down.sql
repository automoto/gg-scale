-- DROP INDEX CONCURRENTLY also cannot run inside a transaction.
DROP INDEX CONCURRENTLY IF EXISTS player_accounts_display_name_idx;
