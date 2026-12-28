//go:build integration

package projectadmin_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/tenant"
)

// A change that needs a second connection while it holds one can stop all
// database work when enough of them run at the same time.
func TestUpdateAPIKeyFeatures_should_use_one_connection(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := f.owner.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	pool := db.NewPool(one)
	authz, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authz.Close)
	require.NoError(t, authz.SetControlPanelMembershipRole(f.user.UserID, f.tenantID, "owner"))
	_, err = f.owner.Exec(ctx, `INSERT INTO feature_grants (tenant_id, project_id, feature, enabled) VALUES ($1, $2, 'p2p_relay', true)`, f.tenantID, f.project)
	require.NoError(t, err)
	var key int64
	require.NoError(t, f.owner.QueryRow(ctx,
		`INSERT INTO api_keys (tenant_id, project_id, key_hash, key_type) VALUES ($1, $2, '\x01', 'secret') RETURNING id`,
		f.tenantID, f.project).Scan(&key))

	err = projectadmin.UpdateAPIKeyFeatures(ctx, pool, authz, nil, projectadmin.KeySwitches{RelayEnabled: true},
		f.tenantID, projectadmin.KeyScope{TenantWide: true}, key, []string{tenant.ScopeP2PRelay}, f.user)

	assert.NoError(t, err)
}
