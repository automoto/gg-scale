//go:build integration

// e2e:bucket b

package controlpanel_test

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

// panelPlugin is a plugin backend that the edit page needs. No test
// allocates through it.
type panelPlugin struct{}

func (panelPlugin) Name() string { return "plugin:demo" }

func (panelPlugin) Allocate(context.Context, *fleet.Connection, fleet.AllocationRequest) (*fleet.Allocation, error) {
	return nil, fleet.ErrUnsupported
}

func (panelPlugin) Deallocate(context.Context, *fleet.Connection, fleet.AllocationID, string) error {
	return nil
}

func (panelPlugin) Status(context.Context, *fleet.Connection, fleet.AllocationID, string) (fleet.Status, error) {
	return fleet.StatusReady, nil
}

func (panelPlugin) Watch(context.Context, *fleet.Connection, fleet.AllocationID, string) (<-chan fleet.StatusUpdate, error) {
	return nil, fleet.ErrUnsupported
}

func (panelPlugin) HealthCheck(context.Context, *fleet.Connection) error { return nil }

// A fleet with the backend name of an earlier release ("agones") shows the
// Agones form. A save of that form must not store an empty config: the
// backend has no feature grant, so the save is refused before the store, and
// the stored config stays.
func TestFleetEdit_should_keep_the_config_of_a_fleet_with_the_old_agones_name(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()
	userID := createPlatformAdminUser(t, raw, "fleet-admin@example.com")
	var tenantID, fleetID int64
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('fleet-test') RETURNING id`).Scan(&tenantID))
	projectID := createLeaderboardProject(t, raw, tenantID, "game")
	_, err := raw.Exec(ctx, `INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES
		($1, 'dedicated_servers', true), ($1, 'fleet_plugin_backend', true)`, tenantID)
	require.NoError(t, err)
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO fleets (tenant_id, project_id, name, backend, config)
		VALUES ($1, $2, 'arena', 'agones', '{"fleet_name":"arena-fleet"}') RETURNING id`, tenantID, projectID).Scan(&fleetID))
	store := fleet.NewPostgresFleetStore(pool, nil)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Config: controlpanel.Config{Mount: true, FleetEnabled: true}, Mailer: noopMailer, RBAC: authorizer,
		Fleet:            fleet.NewManager(fleet.NewPostgresStore(pool), store, panelPlugin{}, fleet.ManagerOptions{Grants: testgrants.Allow{}}),
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "fleet-admin@example.com")
	fleetURL := srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectID, 10) + "/fleets/" + strconv.FormatInt(fleetID, 10)

	// Act: the fields of the Agones form.
	save, saveBody := tfPostForm(t, admin, fleetURL, url.Values{
		"_csrf": {csrf}, "name": {"arena"}, "fleet_name": {"arena-fleet"},
	})

	// Assert
	var stored string
	require.NoError(t, raw.QueryRow(ctx, `SELECT config::text FROM fleets WHERE id = $1`, fleetID).Scan(&stored))
	assert.Equal(t,
		[]any{http.StatusForbidden, "forbidden", `{"fleet_name": "arena-fleet"}`},
		[]any{save.StatusCode, strings.TrimSpace(saveBody), stored})
}

// Two fleets of one project have the same config key. The stored value of
// fleet a, copied into fleet b by SQL, does not open there: the edit page of
// fleet b shows the key with no value, and a save that keeps the value is
// refused. A save of fleet a that keeps its value still works.
func TestFleetEdit_should_not_open_a_value_copied_from_another_fleet_of_the_project(t *testing.T) {
	// Arrange
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()
	userID := createPlatformAdminUser(t, raw, "fleet-admin@example.com")
	var tenantID int64
	require.NoError(t, raw.QueryRow(ctx, `INSERT INTO tenants (name) VALUES ('fleet-test') RETURNING id`).Scan(&tenantID))
	projectID := createLeaderboardProject(t, raw, tenantID, "game")
	_, err := raw.Exec(ctx, `INSERT INTO feature_grants (tenant_id, feature, enabled) VALUES
		($1, 'dedicated_servers', true), ($1, 'fleet_plugin_backend', true)`, tenantID)
	require.NoError(t, err)
	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	data, err := secretseal.NewDataCipher(key)
	require.NoError(t, err)
	store := fleet.NewPostgresFleetStore(pool, data)
	tenantCtx := db.WithTenant(ctx, tenantID)
	create := func(name, token string) int64 {
		f, err := store.CreateFleet(tenantCtx, tenantID, fleet.FleetCreate{
			ProjectID: projectID, Name: name, Backend: "plugin:demo", Config: map[string]string{"api_token": token},
		}, projectadmin.Actor{UserID: userID})
		require.NoError(t, err)
		return f.ID
	}
	idA, idB := create("a", "tok-OF-FLEET-A"), create("b", "tok-OF-FLEET-B")
	_, err = raw.Exec(ctx, `UPDATE fleets SET config = (SELECT config FROM fleets WHERE id = $1) WHERE id = $2`, idA, idB)
	require.NoError(t, err)

	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: pool, Config: controlpanel.Config{Mount: true, FleetEnabled: true}, Mailer: noopMailer, RBAC: authorizer,
		Fleet:            fleet.NewManager(fleet.NewPostgresStore(pool), store, panelPlugin{}, fleet.ManagerOptions{Grants: testgrants.Allow{}}),
		VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	admin, csrf := loginAsAdmin(t, srv, raw, userID, "fleet-admin@example.com")
	fleetURL := func(id int64) string {
		return srv.URL + pathControlPanel + "/tenants/" + strconv.FormatInt(tenantID, 10) +
			"/projects/" + strconv.FormatInt(projectID, 10) + "/fleets/" + strconv.FormatInt(id, 10)
	}
	keepValue := func(name string) url.Values {
		return url.Values{"_csrf": {csrf}, "name": {name}, "config_key[]": {"api_token"}, "config_value[]": {""}}
	}

	// Act
	page, pageBody := tfGet(t, admin, fleetURL(idB))
	saveB, saveBody := tfPostForm(t, admin, fleetURL(idB), keepValue("b2"))
	saveA, _ := tfPostForm(t, admin, fleetURL(idA), keepValue("a2"))

	// Assert
	savedA, err := store.GetByID(tenantCtx, idA)
	require.NoError(t, err)
	openedA, openErr := savedA.OpenedConfig(tenantCtx)
	assert.Equal(t,
		[]any{http.StatusOK, true, false, false, http.StatusUnprocessableEntity, true, http.StatusSeeOther, nil, "tok-OF-FLEET-A"},
		[]any{
			page.StatusCode, strings.Contains(pageBody, "api_token"),
			strings.Contains(pageBody, "tok-OF-FLEET-A"), strings.Contains(pageBody, "ggseal2:"),
			saveB.StatusCode, strings.Contains(saveBody, "cannot be opened"),
			saveA.StatusCode, openErr, openedA["api_token"],
		})
}
