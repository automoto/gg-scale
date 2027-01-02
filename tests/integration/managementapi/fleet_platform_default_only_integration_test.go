//go:build integration

package managementapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/managementtoken"
)

// With only a platform default (FLEET_BACKEND set, FLEET_PROJECT_PLUGINS
// empty) and every grant on, the connection routes serve no connection, and
// a start runs on the platform default as before: its row has no
// connection.
func TestPlatformDefaultOnly_should_serve_no_connection_and_start_as_before(t *testing.T) {
	// Arrange
	f := newFleetFixture(t)
	f.exec(`INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES ($1, 'fleet_connections', true)`, f.tenantA)
	f.fleet(f.projectA, "alpha")
	tok := f.scopedToken(managementtoken.ScopeFleetConnectionsRead, managementtoken.ScopeFleetRead, managementtoken.ScopeAllocationsWrite)

	// Act
	list := f.do(tok, http.MethodGet, connectionsPath, "")
	start := f.do(tok, http.MethodPost, allocationsPath, `{"fleet":"alpha","region":"eu"}`)

	// Assert
	assert.Equal(t,
		[]any{http.StatusServiceUnavailable, true, http.StatusOK, int64(1)},
		[]any{list.status, strings.Contains(list.raw, "fleet connections are not configured on this server"), start.status,
			f.scalar(`SELECT count(*) FROM game_server_allocations WHERE connection_id IS NULL AND backend_ref = 'gs-new'`)},
		list.raw+start.raw)
}
