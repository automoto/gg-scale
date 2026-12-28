//go:build integration

package jobs_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/jobs"
)

func TestSweepExpiredConnectionGrants_removes_expired_rows_across_tenants(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()

	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name) VALUES (7101, 'expired grant'), (7102, 'live grant');
INSERT INTO realtime_connection_cap_states (
    tenant_id, region, sustained, ceiling, burst_remaining_ns, last_assessed_at
) VALUES
    (7101, 'us-east', 100, 200, 300000000000, transaction_timestamp()),
    (7102, 'us-west', 100, 200, 300000000000, transaction_timestamp());
INSERT INTO realtime_connection_grants (
    tenant_id, region, holder_id, allocated, used, expires_at
) VALUES
    (7101, 'us-east', 'dead-holder', 32, 0, transaction_timestamp() - interval '1 minute'),
    (7102, 'us-west', 'live-holder', 32, 1, transaction_timestamp() + interval '1 minute')`)
	require.NoError(t, err)

	require.NoError(t, jobs.SweepExpiredConnectionGrants(ctx, appRolePool(t, raw)))

	var expiredRows, liveRows int64
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT count(*) FROM realtime_connection_grants WHERE holder_id = 'dead-holder'`).Scan(&expiredRows))
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT count(*) FROM realtime_connection_grants WHERE holder_id = 'live-holder'`).Scan(&liveRows))
	assert.Zero(t, expiredRows)
	assert.Equal(t, int64(1), liveRows)
}

func TestSweepExpiredConnectionGrants_should_clean_the_other_tenants_when_one_fails(t *testing.T) {
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name) SELECT n, 'grant ' || n FROM generate_series(7101, 7110) n;
INSERT INTO realtime_connection_cap_states (tenant_id, region, sustained, ceiling, burst_remaining_ns, last_assessed_at)
SELECT n, 'us-east', 100, 200, 0, now() FROM generate_series(7101, 7110) n;
INSERT INTO realtime_connection_grants (tenant_id, region, holder_id, allocated, used, expires_at)
SELECT n, 'us-east', 'dead-holder', 32, 0, now() - interval '1 minute' FROM generate_series(7101, 7110) n;
CREATE FUNCTION refuse_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
CREATE TRIGGER refuse_delete BEFORE DELETE ON realtime_connection_grants
FOR EACH ROW WHEN (OLD.tenant_id = 7105) EXECUTE FUNCTION refuse_delete()`)
	require.NoError(t, err)

	err = jobs.SweepExpiredConnectionGrants(ctx, appRolePool(t, raw))

	var left int
	require.NoError(t, raw.QueryRow(ctx, `SELECT count(*) FROM realtime_connection_grants`).Scan(&left))
	assert.Error(t, err)
	assert.Equal(t, 1, left)
}
