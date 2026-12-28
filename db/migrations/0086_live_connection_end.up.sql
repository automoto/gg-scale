-- login_id is the same for each session row of one sign-in: a refresh copies it
-- to the new row. A live connection knows the sign-in that it belongs to, so a
-- logout can end it. NULL is a row from a release that did not write it.
ALTER TABLE sessions ADD COLUMN login_id text;

-- What a ticket connection needs to end with its session.
ALTER TABLE realtime_tickets
    ADD COLUMN login_id text,
    ADD COLUMN session_expires_at timestamptz;

-- connection_id is the live connection that keeps the presence row online, and
-- after online_until the player reads as offline. NULL is a player with no
-- live connection yet: its status stays as it was set.
ALTER TABLE presence
    ADD COLUMN connection_id text,
    ADD COLUMN online_until timestamptz;
