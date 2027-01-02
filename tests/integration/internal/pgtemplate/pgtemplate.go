// Package pgtemplate gives each integration test its own database on one
// Postgres server that the test package shares. The server holds a migrated
// template database; each test gets a copy of it (CREATE DATABASE ...
// TEMPLATE), so no test sees the rows of another test.
//
// Roles, server settings and the server-wide views (pg_stat_activity,
// pg_locks) stay shared. A test that counts lock waits in those views must
// count only the sessions of its own database (datname =
// current_database()).
//
// Roles and role settings belong to the whole server: a CREATE ROLE or an
// ALTER ROLE ... SET of one test is still there in the next test. An open
// session on the template database stops every copy, so no test may connect
// to it.
package pgtemplate

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/automoto/gg-scale/internal/migrate"
)

const templateDB = "ggscale_template"

// Server is one Postgres container with a migrated template database. It
// starts when the first test asks for a database.
type Server struct {
	prefix string

	once        sync.Once
	err         error
	ctr         *tcpostgres.PostgresContainer
	admin       *pgxpool.Pool
	templateDSN string
	seq         atomic.Uint64
}

// New returns a server that is not started. prefix starts the name of each
// test database.
func New(prefix string) *Server {
	return &Server{prefix: prefix}
}

// Database creates a copy of the migrated template for the test and returns
// its DSN, as the role that ran the migrations. The copy is dropped when the
// test ends.
func (s *Server) Database(t testing.TB) string {
	t.Helper()
	s.once.Do(func() { s.err = s.start(context.Background()) })
	require.NoError(t, s.err, "start the shared Postgres server")

	name := fmt.Sprintf("%s_%d", s.prefix, s.seq.Add(1))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err := s.admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+
		" WITH TEMPLATE "+pgx.Identifier{templateDB}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		// A database that stays can change the result of a later test.
		if err := s.drop(name); err != nil {
			t.Errorf("drop test database %s: %v", name, err)
		}
	})
	dsn, err := dsnFor(s.templateDSN, name)
	require.NoError(t, err)
	return dsn
}

// Close stops the server. Call it from TestMain after m.Run.
func (s *Server) Close() {
	if s.admin != nil {
		s.admin.Close()
	}
	if s.ctr == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = s.ctr.Terminate(ctx)
}

func (s *Server) start(ctx context.Context) error {
	ctr, err := tcpostgres.Run(ctx, "postgres:17",
		tcpostgres.WithDatabase(templateDB),
		tcpostgres.WithUsername("ggscale"),
		tcpostgres.WithPassword("ggscale"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		return err
	}
	s.ctr = ctr
	s.templateDSN, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return err
	}
	dir, err := migrationsDir()
	if err != nil {
		return err
	}
	r, err := migrate.New(s.templateDSN, dir)
	if err != nil {
		return err
	}
	// The runner must close before a copy starts: Postgres copies no
	// template that has a session open.
	if err := errors.Join(r.Up(), r.Close()); err != nil {
		return err
	}
	adminDSN, err := dsnFor(s.templateDSN, "postgres")
	if err != nil {
		return err
	}
	s.admin, err = pgxpool.New(ctx, adminDSN)
	return err
}

func (s *Server) drop(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := s.admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	return err
}

// migrationsDir finds db/migrations from the path of this file, so a test
// package at any depth can use the server.
func migrationsDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("pgtemplate: find the path of the source file")
	}
	return filepath.Abs(filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "db", "migrations"))
}

func dsnFor(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	u.Path = "/" + name
	return u.String(), nil
}
