-- The renewal worker of a process charges the burst time of all its tenants in
-- one batch. It runs without a request tenant, like the grant policies of the
-- same worker. The lock (FOR UPDATE) needs the update policy too.
CREATE POLICY realtime_connection_cap_states_worker_select
    ON realtime_connection_cap_states
    FOR SELECT
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);

CREATE POLICY realtime_connection_cap_states_worker_update
    ON realtime_connection_cap_states
    FOR UPDATE
    USING (NULLIF(current_setting('app.tenant_id', true), '') IS NULL)
    WITH CHECK (NULLIF(current_setting('app.tenant_id', true), '') IS NULL);
