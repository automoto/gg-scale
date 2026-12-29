ALTER TABLE presence DROP COLUMN online_until, DROP COLUMN connection_id;
ALTER TABLE realtime_tickets DROP COLUMN session_expires_at, DROP COLUMN login_id;
ALTER TABLE sessions DROP COLUMN login_id;
