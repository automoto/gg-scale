package controlpanel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/managementtoken"
	"github.com/automoto/gg-scale/internal/rbac"
)

// With the fleet switch on and FLEET_PROJECT_PLUGINS empty, the server has
// not raised the release floor, so no fleet connection data may be written.
// Each test reaches its refusal with no pool: a database write would panic.
var connectionsOff = Config{FleetEnabled: true}

func TestUpdateTenantFeatureHandler_should_refuse_the_fleet_connections_grant_with_the_switch_off(t *testing.T) {
	_, req := adminHandlerRequest(t, url.Values{"feature": {"fleet_connections"}, "enabled": {"on"}})
	session, _ := sessionFromContext(req.Context())
	session.User.IsPlatformAdmin = true
	req = req.WithContext(contextWithSession(req.Context(), session))
	h := &Handler{cfg: connectionsOff}
	rr := httptest.NewRecorder()

	h.updateTenantFeatureHandler(rr, req)

	assert.Contains(t, rr.Header().Get("Location"), string(flashFeatureSwitchOff))
}

func TestSubmitChangeRequestHandler_should_refuse_a_fleet_connections_request_with_the_switch_off(t *testing.T) {
	_, req := adminHandlerRequest(t, url.Values{"kind": {changeKindFeature}, "feature": {"fleet_connections"}})
	h := &Handler{cfg: connectionsOff}
	rr := httptest.NewRecorder()

	h.submitChangeRequestHandler(rr, req)

	assert.Contains(t, rr.Header().Get("Location"), string(flashRequestFeatureInvalid))
}

func TestApplyChangeRequest_should_refuse_the_fleet_connections_grant_with_the_switch_off(t *testing.T) {
	feature := "fleet_connections"
	h := &Handler{cfg: connectionsOff}

	err := h.applyChangeRequest(context.Background(), nil, sqlcgen.GetTenantChangeRequestByIDRow{ID: 3, Kind: changeKindFeature, Feature: &feature}, 1)

	assert.ErrorIs(t, err, errFeatureSwitchOff)
}

func TestFeatureGate_should_turn_off_the_fleet_connections_row_with_no_project_plugin(t *testing.T) {
	h := &Handler{cfg: connectionsOff}

	got, err := h.featureGate(context.Background(), 1, 2, rbac.FeatureFleetConnections)

	assert.Equal(t, []any{nil, reasonSwitch}, []any{err, got})
}

func TestScopesFromAccessForm_should_refuse_the_fleet_connections_scope_when_its_row_is_turned_off(t *testing.T) {
	rows, risky := accessOptions(managementtoken.ScopeNames(), map[string]string{"fleet_connections": reasonSwitch})

	_, err := scopesFromAccessForm(url.Values{"access_fleet_connections": {accessRead}}, rows, risky)

	assert.Error(t, err)
}

func TestRequireConnectionsSwitch_should_hide_the_connection_routes_with_the_switch_off(t *testing.T) {
	h := &Handler{cfg: connectionsOff}
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("the route ran") })
	rr := httptest.NewRecorder()

	h.requireConnectionsSwitch(next).ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/", nil))

	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestProjectConnections_should_offer_no_connection_to_a_fleet_form_with_the_switch_off(t *testing.T) {
	h := &Handler{cfg: connectionsOff}

	got := h.projectConnections(context.Background(), 1, 2)

	assert.Empty(t, got.choices())
}
