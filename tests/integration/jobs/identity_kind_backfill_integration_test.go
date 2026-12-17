//go:build integration

package jobs_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/jobs"
)

// The backfill stores the kind of every player that has none, from its
// history, in batches and for each tenant. A stored kind stays as it is.
func TestBackfillPlayerIdentityKinds_should_store_the_kind_of_players_that_have_none(t *testing.T) {
	// Arrange
	_, raw := startJobsDB(t)
	ctx := context.Background()
	_, err := raw.Exec(ctx, `
INSERT INTO tenants (id, name) VALUES (8201, 'kind-a'), (8202, 'kind-b');
INSERT INTO projects (id, tenant_id, name) VALUES (8201, 8201, 'p-a'), (8202, 8202, 'p-b');
INSERT INTO project_players (id, tenant_id, project_id, external_id, identity_kind)
VALUES
    (8211, 8201, 8201, 'anon_0123456789abcdef0123456789abcde1', NULL),
    (8212, 8201, 8201, 'anon_0123456789abcdef0123456789abcde2', NULL),
    (8213, 8201, 8201, 'steam:76561197960265001',               NULL),
    (8214, 8201, 8201, 'steam:76561197960265002',               NULL),
    (8215, 8201, 8201, 'studio-1',                              NULL),
    (8216, 8201, 8201, 'anon_0123456789abcdef0123456789abcde6', 'custom'),
    (8221, 8202, 8202, 'anon_0123456789abcdef0123456789abcde1', NULL);
INSERT INTO audit_log (tenant_id, actor_user_id, action)
VALUES
    (8201, 8211, 'auth.anonymous'),
    (8201, 8212, 'auth.custom_token'),
    (8201, 8213, 'auth.custom_token'),
    (8201, 8214, 'auth.steam'),
    (8201, 8215, 'auth.custom_token'),
    (8201, 8216, 'auth.anonymous'),
    (8202, 8221, 'auth.custom_token')`)
	require.NoError(t, err)
	pool := appRolePool(t, raw)

	// Act: a batch of 2, so the first tenant needs three batches.
	first := jobs.BackfillPlayerIdentityKinds(ctx, pool, 2)
	second := jobs.BackfillPlayerIdentityKinds(ctx, pool, 2)

	// Assert
	require.NoError(t, first)
	require.NoError(t, second)
	got := map[int64]string{}
	rows, err := raw.Query(ctx, `SELECT id, COALESCE(identity_kind, 'unset') FROM project_players WHERE tenant_id IN (8201, 8202)`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id int64
		var kind string
		require.NoError(t, rows.Scan(&id, &kind))
		got[id] = kind
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[int64]string{
		8211: "generated",
		8212: "custom",
		8213: "custom",
		8214: "steam",
		8215: "custom",
		8216: "custom", // stored before the sweep: not changed
		8221: "custom",
	}, got)
}
