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

// Two keys, so that a router that uses one fixed key fails for at least one
// of them.
func TestControlPanelCSRF_should_serve_the_token_of_the_key_in_the_router_deps(t *testing.T) {
	for name, key := range map[string][]byte{
		"test_key":  []byte(testControlPanelCSRFKey),
		"other_key": bytes.Repeat([]byte{0x33}, controlpanel.CSRFKeySize),
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			c := startCluster(t)
			seedControlPanelUser(t, c, "owner@example.com", "correct-horse-battery-staple", true)
			srv, _ := newControlPanelIntegrationServerWithCSRFKey(t, c, controlpanel.DisabledBootstrap(), key)

			// Act
			cookie, served := controlPanelLoginCookieAndCSRF(t, srv.URL, "owner@example.com", "correct-horse-battery-staple")

			// Assert
			refreshHash := sha256.Sum256([]byte(cookie.Value))
			var id int64
			var createdAt time.Time
			require.NoError(t, c.bootstrapPool.QueryRow(context.Background(),
				`SELECT id, created_at FROM control_panel_sessions WHERE refresh_hash = $1`, refreshHash[:]).Scan(&id, &createdAt))
			assert.Equal(t, controlpanel.CSRFToken(key, id, createdAt, refreshHash[:]), served)
		})
	}
}
