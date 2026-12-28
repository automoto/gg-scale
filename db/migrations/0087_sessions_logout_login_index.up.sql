-- The check of the live connections looks up the sign-ins that a logout ended.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_logout_login_idx
    ON sessions (login_id) WHERE revoked_reason = 'logout';
