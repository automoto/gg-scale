package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/serverlist"
)

// fleetTestProjectID is the project pin the fleet handlers resolve for the
// dedicated_servers entitlement check.
const fleetTestProjectID int64 = 99

func newServerListTestDeps(t *testing.T) Deps {
	t.Helper()
	authorizer, err := rbac.NewMemoryAuthorizer()
	require.NoError(t, err)
	authorizer.OverrideFeatureForTest(rbac.FeatureDedicatedServers, true)
	return Deps{ServerList: serverlist.New(nil, 30*time.Second, 1000), RBAC: authorizer}
}

// fleetTestRouter mounts the fleet heartbeat + servers-list huma operations on
// a bare /v1 router so the unit tests can drive them over HTTP.
func fleetTestRouter(d Deps) http.Handler {
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		api := groupAPI(r, newHumaConfig("test"))
		registerFleetHeartbeat(api, d)
		registerFleetServersList(api, d)
	})
	return r
}

func fleetRequest(t *testing.T, h http.Handler, method, target, body string, tenantID int64) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, target, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := db.WithTenant(context.Background(), tenantID)
	ctx = db.WithProject(ctx, fleetTestProjectID)
	req = req.WithContext(ctx)
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, req)
	return rw
}

func TestFleetHeartbeat_RejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		body string
		code int
	}{
		{"missing agones_name", `{"fleet":"f","address":"a","max_players":4}`, http.StatusBadRequest},
		{"missing fleet", `{"agones_name":"g","address":"a","max_players":4}`, http.StatusBadRequest},
		{"missing address", `{"agones_name":"g","fleet":"f","max_players":4}`, http.StatusBadRequest},
		{"max_players zero", `{"agones_name":"g","fleet":"f","address":"a","max_players":0}`, http.StatusBadRequest},
		{"current_players negative", `{"agones_name":"g","fleet":"f","address":"a","max_players":4,"current_players":-1}`, http.StatusBadRequest},
		{"current_players over cap", `{"agones_name":"g","fleet":"f","address":"a","max_players":4,"current_players":5}`, http.StatusBadRequest},
		{"invalid json", `not json`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newServerListTestDeps(t)
			rw := fleetRequest(t, fleetTestRouter(d), http.MethodPost, "/v1/fleets/heartbeat", tc.body, 1)
			assert.Equal(t, tc.code, rw.Code, rw.Body.String())
		})
	}
}

// When ServerList is nil (operator-disabled), both endpoints return 503
// instead of nil-dereferencing.
func TestServerList_503WhenNotConfigured(t *testing.T) {
	d := Deps{ServerList: nil}
	h := fleetTestRouter(d)

	hb := fleetRequest(t, h, http.MethodPost, "/v1/fleets/heartbeat",
		`{"agones_name":"g","fleet":"f","address":"a","max_players":4}`, 1)
	assert.Equal(t, http.StatusServiceUnavailable, hb.Code, hb.Body.String())

	list := fleetRequest(t, h, http.MethodGet, "/v1/fleets/f/servers", "", 1)
	assert.Equal(t, http.StatusServiceUnavailable, list.Code, list.Body.String())
}
