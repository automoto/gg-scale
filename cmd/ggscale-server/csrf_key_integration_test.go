//go:build integration

package main

import (
	"context"
	"crypto/sha256"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/controlpanel"
)

// The control panel of the running server serves the CSRF token of the key
// that its start stored in server_secrets (plain: no root key here).
func TestRun_should_serve_the_csrf_token_of_the_stored_key(t *testing.T) {
	// Arrange
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	dsn := exitTestDSN(t)
	var served, expected string

	// Act
	returned, err := runWithDSN(t, addr, dsn, func() {
		listening := false
		// Stop the server also when an assert below fails. Before it
		// listens, it may have no signal handler yet.
		defer func() {
			if listening {
				p, _ := os.FindProcess(os.Getpid())
				_ = p.Signal(os.Interrupt)
			}
		}()
		require.Eventually(t, func() bool {
			c, derr := net.Dial("tcp", addr)
			if derr != nil {
				return false
			}
			_ = c.Close()
			return true
		}, 40*time.Second, 50*time.Millisecond)
		listening = true
		served, expected = loginAndCompareCSRF(t, "http://"+addr, dsn)
	})

	// Assert
	require.True(t, returned)
	require.NoError(t, err)
	assert.Equal(t, expected, served)
}

// loginAndCompareCSRF logs a seeded user in, and returns the CSRF token of the
// served home page and the token that the stored key gives for the session.
func loginAndCompareCSRF(t *testing.T, baseURL, dsn string) (served, expected string) {
	t.Helper()
	ctx := context.Background()
	owner, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer owner.Close(ctx) //nolint:errcheck
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-horse-battery-staple"), bcrypt.MinCost)
	require.NoError(t, err)
	_, err = owner.Exec(ctx, `INSERT INTO control_panel_users (email, password_hash, email_verified_at) VALUES ($1, $2, now())`,
		"owner@example.com", hash)
	require.NoError(t, err)

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	form := url.Values{"email": {"owner@example.com"}, "password": {"correct-horse-battery-staple"}}
	resp, err := noRedirect.Post(baseURL+"/v1/control-panel/login", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.NotEmpty(t, resp.Cookies())
	cookie := resp.Cookies()[0]

	req, err := http.NewRequest(http.MethodGet, baseURL+"/v1/control-panel", nil)
	require.NoError(t, err)
	req.AddCookie(cookie)
	home, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(home.Body)
	_ = home.Body.Close()
	require.NoError(t, err)
	match := regexp.MustCompile(`name="_csrf" value="([^"]+)"`).FindStringSubmatch(string(body))
	require.Len(t, match, 2, string(body))

	var key []byte
	require.NoError(t, owner.QueryRow(ctx, `SELECT value FROM server_secrets WHERE name = 'control_panel_csrf_key'`).Scan(&key))
	refreshHash := sha256.Sum256([]byte(cookie.Value))
	var id int64
	var createdAt time.Time
	require.NoError(t, owner.QueryRow(ctx, `SELECT id, created_at FROM control_panel_sessions WHERE refresh_hash = $1`,
		refreshHash[:]).Scan(&id, &createdAt))
	return match[1], controlpanel.CSRFToken(key, id, createdAt, refreshHash[:])
}
