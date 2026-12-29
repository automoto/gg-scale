-- The job that deletes ended sessions finds them by their end.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_expiry_idx
    ON sessions (tenant_id, expires_at);
