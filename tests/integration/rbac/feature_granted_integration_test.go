//go:build integration

package rbac_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/rbac"
)

func startMigrated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, "postgres:17",
		tcpostgres.WithDatabase("ggscale_test"),
		tcpostgres.WithUsername("ggscale"),
		tcpostgres.WithPassword("ggscale"),
		tcpostgres.BasicWaitStrategies(),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = ctr.Terminate(shutdownCtx)
	})
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "db", "migrations"))
	require.NoError(t, err)
	r, err := migrate.New(dsn, dir)
	require.NoError(t, err)
	require.NoError(t, r.Up())
	require.NoError(t, r.Close())
	raw, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	return raw
}

// grantFixture is a tenant with a project and an authorizer whose grant
// cache keeps an answer for an hour.
type grantFixture struct {
	raw                 *pgxpool.Pool
	pool                *db.Pool
	authz               *rbac.Authorizer
	tenantID, projectID int64
}

func newGrantFixture(t *testing.T) grantFixture {
	t.Helper()
	ctx := context.Background()
	raw := startMigrated(t)
	f := grantFixture{raw: raw, pool: db.NewPool(raw)}
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('grants') RETURNING id`).Scan(&f.tenantID))
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO projects (tenant_id, name) VALUES ($1, 'p') RETURNING id`, f.tenantID).Scan(&f.projectID))
	authz, err := rbac.NewAuthorizerWithOptions(f.pool, rbac.Options{FeatureGrantCacheTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(authz.Close)
	f.authz = authz
	return f
}

func (f grantFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := f.raw.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func (f grantFixture) grant(t *testing.T) {
	t.Helper()
	f.exec(t, `INSERT INTO feature_grants (tenant_id, feature, enabled, reason) VALUES ($1, 'fleet_connections', true, 'set by the test')`, f.tenantID)
}

// inTenantTx runs fn in a transaction of the tenant, as a store does.
func (f grantFixture) inTenantTx(t *testing.T, fn func(ctx context.Context, tx pgx.Tx)) {
	t.Helper()
	ctx := db.WithTenant(context.Background(), f.tenantID)
	require.NoError(t, f.pool.Q(ctx, func(tx pgx.Tx) error {
		fn(ctx, tx)
		return nil
	}))
}

func TestFeatureGrantedTx_should_read_the_row_and_not_the_cache(t *testing.T) {
	tests := []struct {
		name   string
		remove string
	}{
		{"deleted", `DELETE FROM feature_grants WHERE tenant_id = $1`},
		{"turned_off", `UPDATE feature_grants SET enabled = false, updated_at = now() WHERE tenant_id = $1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange: the cache says granted, then another host removes the
			// grant and this host gets no invalidation.
			f := newGrantFixture(t)
			f.grant(t)
			warm, err := f.authz.FeatureEnabled(context.Background(), f.tenantID, f.projectID, rbac.FeatureFleetConnections)
			require.NoError(t, err)
			require.True(t, warm)
			f.exec(t, tt.remove, f.tenantID)

			// Act
			var cached, granted bool
			var cachedErr, grantedErr error
			f.inTenantTx(t, func(ctx context.Context, tx pgx.Tx) {
				cached, cachedErr = f.authz.FeatureEnabledTx(ctx, tx, f.tenantID, f.projectID, rbac.FeatureFleetConnections)
				granted, grantedErr = f.authz.FeatureGrantedTx(ctx, tx, f.tenantID, f.projectID, rbac.FeatureFleetConnections)
			})

			// Assert: the cached read still says granted, the row read does not.
			assert.Equal(t, []any{nil, true, nil, false}, []any{cachedErr, cached, grantedErr, granted})
		})
	}
}

func TestFeatureGrantedTx_should_not_write_the_cache(t *testing.T) {
	// Arrange
	f := newGrantFixture(t)
	f.grant(t)
	var granted bool
	f.inTenantTx(t, func(ctx context.Context, tx pgx.Tx) {
		var err error
		granted, err = f.authz.FeatureGrantedTx(ctx, tx, f.tenantID, f.projectID, rbac.FeatureFleetConnections)
		require.NoError(t, err)
	})
	f.exec(t, `DELETE FROM feature_grants WHERE tenant_id = $1`, f.tenantID)

	// Act: a cached read now reads the row, because no answer was cached.
	cached, err := f.authz.FeatureEnabled(context.Background(), f.tenantID, f.projectID, rbac.FeatureFleetConnections)

	// Assert
	assert.Equal(t, []any{true, nil, false}, []any{granted, err, cached})
}

func TestFeatureGrantedTx_should_prefer_the_project_row(t *testing.T) {
	// Arrange
	f := newGrantFixture(t)
	f.grant(t)
	f.exec(t, `INSERT INTO feature_grants (tenant_id, project_id, feature, enabled, reason)
		VALUES ($1, $2, 'fleet_connections', false, 'off for the project')`, f.tenantID, f.projectID)

	// Act
	var granted bool
	var err error
	f.inTenantTx(t, func(ctx context.Context, tx pgx.Tx) {
		granted, err = f.authz.FeatureGrantedTx(ctx, tx, f.tenantID, f.projectID, rbac.FeatureFleetConnections)
	})

	// Assert
	assert.Equal(t, []any{nil, false}, []any{err, granted})
}
