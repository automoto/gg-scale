//go:build integration

package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	migraterunner "github.com/automoto/gg-scale/internal/migrate"
)

// exitTestDSN gives a new database.
func exitTestDSN(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, "postgres:17",
		tcpostgres.WithUsername("ggscale"), tcpostgres.WithPassword("ggscale"),
		tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer conn.Close(ctx) //nolint:errcheck
	name := fmt.Sprintf("exit_%d", time.Now().UnixNano())
	_, err = conn.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// runWithAddr starts the server on a new database and reports whether run()
// returned in time.
func runWithAddr(t *testing.T, addr string, after func()) (returned bool, err error) {
	t.Helper()
	return runWithDSN(t, addr, exitTestDSN(t), after)
}

// runWithDSN starts the server on the database dsn and reports whether run()
// returned in time.
func runWithDSN(t *testing.T, addr, dsn string, after func()) (returned bool, err error) {
	t.Helper()
	migrations, err := filepath.Abs(filepath.Join("..", "..", "db", "migrations"))
	require.NoError(t, err)
	for k, v := range map[string]string{
		"ENV": "dev", "ALLOW_INSECURE_DEV_BIND": "true", "LOG_LEVEL": "error",
		"DATABASE_URL": dsn, "MIGRATIONS_DIR": migrations,
		"HTTP_ADDR": addr, "MAIL_PROVIDER": "noop", "DRAIN_TIMEOUT": "1s",
	} {
		t.Setenv(k, v)
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	if after != nil {
		after()
	}
	select {
	case err := <-done:
		return true, err
	case <-time.After(45 * time.Second):
		return false, nil
	}
}

func TestRun_should_exit_with_an_error_when_the_http_port_is_in_use(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close() //nolint:errcheck

	returned, err := runWithAddr(t, ln.Addr().String(), nil)

	require.True(t, returned, "run() did not return 45 s after the listen error")
	assert.ErrorContains(t, err, "http listen")
}

func TestRun_should_exit_after_sigterm_when_the_port_is_free(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	returned, err := runWithAddr(t, addr, func() {
		require.Eventually(t, func() bool {
			c, derr := net.Dial("tcp", addr)
			if derr != nil {
				return false
			}
			_ = c.Close()
			return true
		}, 40*time.Second, 50*time.Millisecond)
		p, _ := os.FindProcess(os.Getpid())
		_ = p.Signal(os.Interrupt)
	})

	require.True(t, returned)
	assert.NoError(t, err)
}

// run() fails after the migrations (a project plugin that is not there, or
// the port in use), so each case reads the floor that the start left.
func TestRun_should_raise_the_release_floor_only_with_the_fleet_connections_on(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantMin uint
	}{
		{"should_raise_the_floor_with_the_switch_on", map[string]string{
			"FEATURE_FLEET_ENABLED": "true", "FLEET_PROJECT_PLUGINS": "missing",
			"SERVER_ENC_KEY": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		}, migraterunner.FleetConnectionsFloor},
		{"should_keep_the_floor_of_the_migrations_with_the_switch_off", nil, 98},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer ln.Close() //nolint:errcheck
			t.Setenv("FLEET_PLUGIN_DIR", t.TempDir())
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			dsn := exitTestDSN(t)

			returned, _ := runWithDSN(t, ln.Addr().String(), dsn, nil)

			require.True(t, returned, "run() did not return")
			conn, err := pgx.Connect(context.Background(), dsn)
			require.NoError(t, err)
			defer conn.Close(context.Background()) //nolint:errcheck
			var floor uint
			require.NoError(t, conn.QueryRow(context.Background(), `SELECT min_bundled_version FROM schema_compat`).Scan(&floor))
			assert.Equal(t, tc.wantMin, floor)
		})
	}
}
