//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/migrate"
)

const connectionMarker = "tok-CONNMARKER-91c2"

// connectionsDB is a migrated database with two tenants. owner is the role
// that ran the migrations; app runs as ggscale_app, which row level
// security binds, as the server does.
type connectionsDB struct {
	owner *pgxpool.Pool
	app   *db.Pool
	// tenant A has projects a1 and a2, tenant B has project b1.
	tenantA, tenantB int64
	a1, a2, b1       int64
}

func startConnectionsDB(t *testing.T) connectionsDB {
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

	owner, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(owner.Close)
	cfg := owner.Config()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	app, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(app.Close)

	d := connectionsDB{owner: owner, app: db.NewPool(app)}
	d.tenantA, d.a1 = insertTenantProject(t, owner, "tenant-a")
	require.NoError(t, owner.QueryRow(ctx, `INSERT INTO projects (tenant_id, name) VALUES ($1, 'second') RETURNING id`, d.tenantA).Scan(&d.a2))
	d.tenantB, d.b1 = insertTenantProject(t, owner, "tenant-b")
	return d
}

func insertTenantProject(t *testing.T, owner *pgxpool.Pool, name string) (tenantID, projectID int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, owner.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ($1) RETURNING id`, name).Scan(&tenantID))
	require.NoError(t, owner.QueryRow(ctx, `INSERT INTO projects (tenant_id, name) VALUES ($1, 'p') RETURNING id`, tenantID).Scan(&projectID))
	return tenantID, projectID
}

func (d connectionsDB) store(t *testing.T) *fleet.ConnectionStore {
	t.Helper()
	s, err := fleet.NewConnectionStore(d.app, testDataCipher(t))
	require.NoError(t, err)
	return s
}

func createConnection(t *testing.T, s *fleet.ConnectionStore, tenantID, projectID int64, name string) *fleet.Connection {
	t.Helper()
	c, err := s.Create(context.Background(), tenantID, fleet.ConnectionCreate{
		ProjectID: projectID, Name: name, Plugin: "agones",
		Settings: map[string]string{"api_url": "https://k8s.example.com"},
		Secrets:  fleet.Secrets{"service_account_token": connectionMarker + "-" + name},
	})
	require.NoError(t, err)
	return c
}

// openStored reads a connection as its tenant and opens its credentials.
func openStored(t *testing.T, s *fleet.ConnectionStore, tenantID, projectID, id int64) (fleet.Secrets, error) {
	t.Helper()
	c, err := s.Get(db.WithTenant(context.Background(), tenantID), projectID, id)
	require.NoError(t, err)
	err = s.Open(c)
	return c.Secrets, err
}

// asOwner runs a statement as the migration role, as a person with write
// access to the database could.
func (d connectionsDB) asOwner(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := d.owner.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func TestConnectionStore_should_open_the_credentials_it_sealed(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)
	c := createConnection(t, s, d.tenantA, d.a1, "own")

	// Act
	got, err := openStored(t, s, d.tenantA, d.a1, c.ID)

	// Assert
	assert.Equal(t, []any{nil, fleet.Secrets{"service_account_token": connectionMarker + "-own"}}, []any{err, got})
}

func TestConnectionStore_should_not_store_a_credential_as_plain_text(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	c := createConnection(t, d.store(t), d.tenantA, d.a1, "own")

	// Act
	var row string
	require.NoError(t, d.owner.QueryRow(context.Background(),
		`SELECT row_to_json(c)::text FROM fleet_connections c WHERE id = $1`, c.ID).Scan(&row))

	// Assert
	assert.Equal(t, []bool{false, true}, []bool{strings.Contains(row, connectionMarker), strings.Contains(row, `"service_account_token": "ggseal2:`)})
}

func TestConnectionStore_should_read_the_keys_and_settings_without_opening(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)
	c := createConnection(t, s, d.tenantA, d.a1, "own")

	// Act
	got, err := s.Get(db.WithTenant(context.Background(), d.tenantA), d.a1, c.ID)

	// Assert
	require.NoError(t, err)
	assert.Equal(t,
		[]any{[]string{"service_account_token"}, map[string]string{"api_url": "https://k8s.example.com"}, fleet.Secrets(nil), int64(1), int64(1)},
		[]any{got.SecretKeys, got.Settings, got.Secrets, got.Version, got.LockedVersion})
}

// A stored credential, copied by SQL into another row or field, does not
// open there. The source row still opens.
func TestOpenConnection_should_refuse_a_value_copied_from_another_connection(t *testing.T) {
	tests := []struct {
		name    string
		project func(d connectionsDB) int64
		copySQL string
	}{
		{"another_connection_of_the_project", func(d connectionsDB) int64 { return d.a1 },
			`UPDATE fleet_connections SET credentials = (SELECT credentials FROM fleet_connections WHERE id = $1) WHERE id = $2`},
		{"a_connection_of_another_project", func(d connectionsDB) int64 { return d.a2 },
			`UPDATE fleet_connections SET credentials = (SELECT credentials FROM fleet_connections WHERE id = $1) WHERE id = $2`},
		{"another_field_of_the_connection", func(d connectionsDB) int64 { return d.a1 },
			`UPDATE fleet_connections SET credentials = jsonb_build_object('other_token',
				(SELECT credentials->>'service_account_token' FROM fleet_connections WHERE id = $1)) WHERE id = $2`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			d := startConnectionsDB(t)
			s := d.store(t)
			src := createConnection(t, s, d.tenantA, d.a1, "source")
			dst := createConnection(t, s, d.tenantA, tt.project(d), "target")
			d.asOwner(t, tt.copySQL, src.ID, dst.ID)

			// Act
			gotDst, errDst := openStored(t, s, d.tenantA, tt.project(d), dst.ID)
			gotSrc, errSrc := openStored(t, s, d.tenantA, d.a1, src.ID)

			// Assert
			assert.Equal(t,
				[]any{true, fleet.Secrets(nil), nil, connectionMarker + "-source"},
				[]any{errors.Is(errDst, fleet.ErrCredentialsNotOpened), gotDst, errSrc, gotSrc["service_account_token"]})
		})
	}
}

// A connection row moved to another project by SQL does not open: the
// project is part of the associated data.
func TestOpenConnection_should_refuse_a_row_moved_to_another_project(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)
	c := createConnection(t, s, d.tenantA, d.a1, "moved")
	d.asOwner(t, `UPDATE fleet_connections SET project_id = $1 WHERE id = $2`, d.a2, c.ID)

	// Act
	got, err := openStored(t, s, d.tenantA, d.a2, c.ID)

	// Assert
	assert.Equal(t, []any{true, fleet.Secrets(nil)}, []any{errors.Is(err, fleet.ErrCredentialsNotOpened), got})
}

func TestOpenConnection_should_refuse_a_plain_value_written_by_sql(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)
	c := createConnection(t, s, d.tenantA, d.a1, "plain")
	d.asOwner(t, `UPDATE fleet_connections SET credentials = jsonb_build_object('service_account_token', $1::text) WHERE id = $2`,
		connectionMarker, c.ID)

	// Act
	got, err := openStored(t, s, d.tenantA, d.a1, c.ID)

	// Assert
	assert.Equal(t, []any{true, fleet.Secrets(nil)}, []any{errors.Is(err, fleet.ErrCredentialsNotOpened), got})
}

func TestConnectionStore_should_not_read_a_connection_of_another_tenant(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)
	c := createConnection(t, s, d.tenantA, d.a1, "own")

	// Act: tenant B asks with the real project and id of tenant A.
	_, err := s.Get(db.WithTenant(context.Background(), d.tenantB), d.a1, c.ID)

	// Assert
	assert.ErrorIs(t, err, fleet.ErrConnectionNotFound)
}

func TestConnectionStore_should_not_read_a_connection_of_another_project(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)
	c := createConnection(t, s, d.tenantA, d.a1, "own")

	// Act
	_, err := s.Get(db.WithTenant(context.Background(), d.tenantA), d.a2, c.ID)

	// Assert
	assert.ErrorIs(t, err, fleet.ErrConnectionNotFound)
}

func TestConnectionStore_should_not_read_a_deleted_connection(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)
	c := createConnection(t, s, d.tenantA, d.a1, "gone")
	d.asOwner(t, `UPDATE fleet_connections SET deleted_at = now(), credentials = '{}' WHERE id = $1`, c.ID)

	// Act
	_, err := s.Get(db.WithTenant(context.Background(), d.tenantA), d.a1, c.ID)

	// Assert
	assert.ErrorIs(t, err, fleet.ErrConnectionNotFound)
}

func TestConnectionStore_should_refuse_to_create_for_a_project_of_another_tenant(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)

	// Act
	_, err := s.Create(context.Background(), d.tenantA, fleet.ConnectionCreate{
		ProjectID: d.b1, Name: "stolen", Plugin: "agones", Secrets: fleet.Secrets{"token": connectionMarker},
	})

	// Assert
	var rows int
	require.NoError(t, d.owner.QueryRow(context.Background(), `SELECT count(*) FROM fleet_connections`).Scan(&rows))
	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionNotFound), rows})
}

func TestConnectionStore_should_refuse_to_create_for_a_deleted_project(t *testing.T) {
	// Arrange
	d := startConnectionsDB(t)
	s := d.store(t)
	d.asOwner(t, `UPDATE projects SET deleted_at = now() WHERE id = $1`, d.a2)

	// Act
	_, err := s.Create(context.Background(), d.tenantA, fleet.ConnectionCreate{ProjectID: d.a2, Name: "late", Plugin: "agones"})

	// Assert
	assert.ErrorIs(t, err, fleet.ErrConnectionNotFound)
}

// appTx runs fn as ggscale_app in a transaction with app.tenant_id set to
// tenantID (0 sets no tenant). The transaction is rolled back.
func (d connectionsDB) appTx(t *testing.T, tenantID int64, fn func(ctx context.Context, tx pgx.Tx) error) error {
	t.Helper()
	ctx := context.Background()
	run := d.app.BootstrapQ
	if tenantID != 0 {
		ctx = db.WithTenant(ctx, tenantID)
		run = d.app.Q
	}
	errRollback := errors.New("rollback")
	err := run(ctx, func(tx pgx.Tx) error {
		if err := fn(ctx, tx); err != nil {
			return err
		}
		return errRollback
	})
	if errors.Is(err, errRollback) {
		return nil
	}
	return err
}

// Row level security, not the store queries, keeps a tenant out of the rows
// of another: each statement here has no tenant predicate.
func TestFleetConnectionsRLS(t *testing.T) {
	d := startConnectionsDB(t)
	c := createConnection(t, d.store(t), d.tenantA, d.a1, "own")
	countRows := func(t *testing.T, tenantID int64) int {
		var n int
		require.NoError(t, d.appTx(t, tenantID, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM fleet_connections`).Scan(&n)
		}))
		return n
	}

	t.Run("should_let_the_tenant_read_its_row", func(t *testing.T) {
		assert.Equal(t, 1, countRows(t, d.tenantA))
	})
	t.Run("should_hide_the_row_from_another_tenant", func(t *testing.T) {
		assert.Equal(t, 0, countRows(t, d.tenantB))
	})
	t.Run("should_hide_the_row_with_no_tenant_set", func(t *testing.T) {
		assert.Equal(t, 0, countRows(t, 0))
	})
	t.Run("should_not_let_another_tenant_update_the_row", func(t *testing.T) {
		var tag int64
		require.NoError(t, d.appTx(t, d.tenantB, func(ctx context.Context, tx pgx.Tx) error {
			res, err := tx.Exec(ctx, `UPDATE fleet_connections SET credentials = '{}' WHERE id = $1`, c.ID)
			tag = res.RowsAffected()
			return err
		}))
		assert.Equal(t, int64(0), tag)
	})
	t.Run("should_not_let_a_tenant_move_its_row_to_another_tenant", func(t *testing.T) {
		err := d.appTx(t, d.tenantA, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE fleet_connections SET tenant_id = $1 WHERE id = $2`, d.tenantB, c.ID)
			return err
		})
		assert.ErrorContains(t, err, "row-level security")
	})
	t.Run("should_not_let_a_tenant_insert_a_row_of_another_tenant", func(t *testing.T) {
		err := d.appTx(t, d.tenantA, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO fleet_connections (id, tenant_id, project_id, name, plugin)
				VALUES (nextval('fleet_connections_id_seq'), $1, $2, 'forged', 'agones')`, d.tenantB, d.b1)
			return err
		})
		assert.ErrorContains(t, err, "row-level security")
	})
	for _, tenant := range []struct {
		name string
		id   int64
	}{{"another_tenant", d.tenantB}, {"the_tenant", d.tenantA}} {
		t.Run("should_not_let_"+tenant.name+"_delete_the_row", func(t *testing.T) {
			err := d.appTx(t, tenant.id, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `DELETE FROM fleet_connections WHERE id = $1`, c.ID)
				return err
			})
			assert.ErrorContains(t, err, "permission denied")
		})
	}
	t.Run("should_not_let_the_app_role_turn_row_level_security_off", func(t *testing.T) {
		err := d.appTx(t, d.tenantB, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL row_security = off`); err != nil {
				return err
			}
			var n int
			return tx.QueryRow(ctx, `SELECT count(*) FROM fleet_connections`).Scan(&n)
		})
		assert.ErrorContains(t, err, "row-level security")
	})
	t.Run("should_keep_the_row_after_the_refused_writes", func(t *testing.T) {
		var tenantID int64
		var credentials string
		require.NoError(t, d.owner.QueryRow(context.Background(),
			`SELECT tenant_id, credentials::text FROM fleet_connections WHERE id = $1`, c.ID).Scan(&tenantID, &credentials))
		assert.Equal(t, []any{d.tenantA, true}, []any{tenantID, strings.Contains(credentials, "ggseal2:")})
	})
}
