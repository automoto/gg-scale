//go:build integration

package secretconvert_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
)

// simplePool opens a pool that runs as ggscale_app with the simple protocol,
// as default_query_exec_mode=simple_protocol in DATABASE_URL does (common
// behind pgbouncer). The arguments go to Postgres as text.
func (d *testDB) simplePool(t *testing.T) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(d.dsn)
	require.NoError(t, err)
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	return db.NewPool(app)
}

func TestLoad_should_convert_each_kind_of_row_with_the_simple_protocol(t *testing.T) {
	// Arrange: a TOTP secret of each kind, a plain Steam key, a legacy fleet
	// value, and a fleet config whose stored text jsonb normalized.
	d := newTestDB(t)
	d.seedEachKind(t)
	tenantID, projectID := d.seedTenant(t, "simple-jsonb")
	var id int64
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`INSERT INTO fleets (tenant_id, project_id, name, backend, config)
		 VALUES ($1, $2, 'simple-jsonb', 'plugin', $3::jsonb) RETURNING id`,
		tenantID, projectID, `{ "zone" :  "gra-\u00e9t\u00e9",   "api_token":"tok-\"quoted\"-back\\slash" }`).Scan(&id))

	// Act
	_, _, err := d.load(t, d.simplePool(t), unreadableSettings)

	// Assert
	require.NoError(t, err)
	assert.True(t, isDataFleetConfig(d.fleetConfig(t, id)))
}

func TestLoad_should_leave_nothing_to_convert_after_a_start_with_the_simple_protocol(t *testing.T) {
	// Arrange
	d := newTestDB(t)
	d.seedEachKind(t)
	_, _, err := d.load(t, d.simplePool(t), unreadableSettings)
	require.NoError(t, err)
	converted := d.snapshot(t)

	// Act: a start with the extended protocol finds no row to convert.
	_, _, err = d.load(t, d.app, unreadableSettings)

	// Assert
	require.NoError(t, err)
	assert.Equal(t, converted, d.snapshot(t))
}
