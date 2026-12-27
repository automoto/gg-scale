-- The delete of a session deletes its signals, and looks them up by session alone.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS game_session_signal_session_idx
    ON game_session_signal (session_id);
