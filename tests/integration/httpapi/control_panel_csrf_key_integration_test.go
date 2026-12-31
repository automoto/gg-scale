//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
)

// servedTokenAndExpected logs in through the router that httpapi.NewRouter
// builds, and returns the CSRF token of the served page and the token that
// controlpanel.CSRFToken computes with key for the same session row.
func servedTokenAndExpected(t *testing.T, key []byte) (served, expected string) {
	t.Helper()
	c := startCluster(t)
	seedControlPanelUser(t, c, "owner@example.com", "correct-horse-battery-staple", true)
	srv := newControlPanelIntegrationServer(t, c, controlpanel.DisabledBootstrap())
	cookie, served := controlPanelLoginCookieAndCSRF(t, srv.URL, "owner@example.com", "correct-horse-battery-staple")
	refreshHash := sha256.Sum256([]byte(cookie.Value))
	var id int64
	var createdAt time.Time
	require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
		`SELECT id, created_at FROM control_panel_sessions WHERE refresh_hash = $1`, refreshHash[:]).Scan(&id, &createdAt))
	return served, controlpanel.CSRFToken(key, id, createdAt, refreshHash[:])
}

func TestControlPanelCSRF_should_serve_the_token_of_the_key_in_the_router_deps(t *testing.T) {
	// Act
	served, expected := servedTokenAndExpected(t, []byte(testControlPanelCSRFKey))

	// Assert
	assert.Equal(t, expected, served)
}

func TestControlPanelCSRF_should_not_serve_the_token_of_another_key(t *testing.T) {
	// Act
	served, other := servedTokenAndExpected(t, bytes.Repeat([]byte{0x33}, controlpanel.CSRFKeySize))

	// Assert
	assert.NotEqual(t, other, served)
}
