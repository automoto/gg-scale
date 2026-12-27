-- DROP INDEX CONCURRENTLY also cannot run inside a transaction.
DROP INDEX CONCURRENTLY IF EXISTS matchmaking_tickets_player_idx;
