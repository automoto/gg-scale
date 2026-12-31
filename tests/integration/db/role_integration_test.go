//go:build integration

package db_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
)

func TestAssertAppRoleHandlesTenantTableOwnerSessionByEnvironment(t *testing.T) {
	ctx := context.Background()
	ownerPool := startMigrated(t)
	poolConfig := ownerPool.Config()
	poolConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	t.Run("production rejects owner login", func(t *testing.T) {
		err := db.AssertAppRole(ctx, pool, true)

		assert.ErrorContains(t, err, "session_user \"ggscale\" can assume a tenant-table owner role")
	})

	t.Run("development permits owner fallback", func(t *testing.T) {
		err := db.AssertAppRole(ctx, pool, false)

		assert.NoError(t, err)
	})
}

// Row level security of server_secrets is not FORCE, so it does not bind the
// owner of the table. An app role that owns it could write any value.
func TestAssertAppRole_should_refuse_an_app_role_that_owns_server_secrets(t *testing.T) {
	// Arrange
	ctx := context.Background()
	ownerPool := startMigrated(t)
	_, err := ownerPool.Exec(ctx, `ALTER TABLE server_secrets OWNER TO ggscale_app`)
	require.NoError(t, err)
	poolConfig := ownerPool.Config()
	poolConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	// Act
	err = db.AssertAppRole(ctx, pool, false)

	// Assert
	assert.ErrorContains(t, err, "db role assertion: ggscale_app must not own tenant tables")
}
