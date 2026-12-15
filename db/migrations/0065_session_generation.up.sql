-- Counts the times that every session of a player was revoked. A session
-- stores the value that its sign-in read, and refresh needs the two to be
-- equal: a session that was inserted while a revoke ran cannot refresh.
-- session_epoch does not serve here: a suspend (disable, ban) bumps it and
-- revokes no session, and those sessions must refresh after the suspend.
ALTER TABLE project_players
    ADD COLUMN session_generation integer NOT NULL DEFAULT 0;

-- NULL: the row is from before this column, or from a release that does not
-- write it. Refresh does not check such a row.
ALTER TABLE sessions
    ADD COLUMN session_generation integer;
