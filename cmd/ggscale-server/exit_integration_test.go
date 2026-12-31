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
