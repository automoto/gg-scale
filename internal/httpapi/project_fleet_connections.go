package httpapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/managementtoken"
)

// fleetConnectionOps are the rows of the fleet connection operations. They
// read a connection and run its test only: no operation writes a connection.
// They are not MCP tools. Each needs the fleet switch and the
// dedicated_servers and fleet_connections grants. The list and the health
// read need the fleet_connections:read scope and the (fleet_connection,
// read) pair of the creator. The test sends the stored credentials to the
// backend, so it needs the fleet_connections:test scope and the
// (fleet_connection, manage) pair, as on the connection page.
var fleetConnectionOps = []projectOp{
	{
		tool:  "list_fleet_connections",
		scope: managementtoken.ScopeFleetConnectionsRead,
		fleet: true, connections: true, noTool: true,
		op: huma.Operation{
			Method: http.MethodGet, Path: "/v1/project/fleet-connections", OperationID: "listProjectFleetConnections",
			Summary: "List fleet connections",
			Description: "Returns the fleet backend connections of the Game Project, sorted by ID and paged: limit is at most 100 " +
				"(the default); send next_cursor as cursor for the next page. Each connection has its plain settings, the keys of its " +
				"secret fields with set true or false, its health, and its version. A secret value is never returned. " +
				"Needs the fleet_connections:read scope, FEATURE_FLEET_ENABLED, and the dedicated_servers and fleet_connections feature grants. " +
				"This operation is not an MCP tool.",
		},
		handler: projectHandler(listFleetConnections),
	},
	{
		tool:  "get_fleet_connection_health",
		scope: managementtoken.ScopeFleetConnectionsRead,
		fleet: true, connections: true, noTool: true,
		op: huma.Operation{
			Method: http.MethodGet, Path: "/v1/project/fleet-connections/{connection_id}/health", OperationID: "getProjectFleetConnectionHealth",
			Summary: "Get the health of a fleet connection",
			Description: "Returns the stored health of one fleet connection: the class of the last probe or test and its time. " +
				"A connection of another Game Project answers 404, as a missing one does. Needs the fleet_connections:read scope. " +
				"This operation is not an MCP tool.",
		},
		handler: projectHandler(getFleetConnectionHealth),
	},
	{
		tool:  "test_fleet_connection",
		scope: managementtoken.ScopeFleetConnectionsTest,
		fleet: true, connections: true, noTool: true,
		op: huma.Operation{
			Method: http.MethodPost, Path: "/v1/project/fleet-connections/{connection_id}/test", OperationID: "testProjectFleetConnection",
			Summary: "Test a fleet connection",
			Description: "Tests the stored values of one fleet connection against its backend and stores the result as its health. " +
				"The test sends the stored credentials to the backend and uses the test budget of the Game Project, so it needs the " +
				"fleet_connections:test scope; fleet_connections:read does not give it. " +
				"Answers 422 with the class of the failure for each test that reached the backend and did not pass, and also when this " +
				"server refuses the test before any backend call (a stored address that it does not allow or cannot resolve, a missing " +
				"secret). Answers 429 when the Game Project used its tests of this minute (FLEET_CONNECTION_TESTS_PER_MINUTE), 503 when " +
				"no live plugin can serve the connection, the connection has too many calls in progress, or this server cannot open " +
				"its stored values, and 404 for a connection of another Game Project. " +
				"This operation is not an MCP tool.",
		},
		handler: projectHandler(testFleetConnection),
	},
}

// projectConnectionSecret is one secret field of a connection. The value is
// never returned.
type projectConnectionSecret struct {
	Key string `json:"key" example:"token"`
	Set bool   `json:"set" doc:"true when a value is stored. The value is never returned."`
}

// projectFleetConnection is a fleet connection as the API shows it. It has
// no secret value.
type projectFleetConnection struct {
	ID              int64                     `json:"id" example:"4"`
	Name            string                    `json:"name" example:"eu-cluster"`
	Plugin          string                    `json:"plugin" example:"agones"`
	Settings        map[string]string         `json:"settings" doc:"The plain settings. A setting of a secret field is never in them."`
	Secrets         []projectConnectionSecret `json:"secrets" doc:"The secret fields of the plugin and the stored secret keys, sorted by key."`
	HealthClass     string                    `json:"health_class" example:"ok" doc:"The class of the last probe or test: ok, unreachable, credentials, permissions, tls, timeout, address_refused, or plugin. Empty before the first check."`
	HealthCheckedAt *time.Time                `json:"health_checked_at" nullable:"true" doc:"The time of the last probe or test. null before the first check."`
	Version         int64                     `json:"version" example:"1"`
}

type projectFleetConnectionList struct {
	Connections []projectFleetConnection `json:"connections"`
	NextCursor  string                   `json:"next_cursor,omitempty" doc:"Send as cursor for the next page. Absent on the last page."`
}

type projectConnectionHealth struct {
	ConnectionID    int64      `json:"connection_id" example:"4"`
	HealthClass     string     `json:"health_class" example:"ok" doc:"The class of the last probe or test: ok, unreachable, credentials, permissions, tls, timeout, address_refused, or plugin. Empty before the first check."`
	HealthCheckedAt *time.Time `json:"health_checked_at" nullable:"true" doc:"The time of the last probe or test. null before the first check."`
	Version         int64      `json:"version" example:"1"`
}

type projectConnectionTest struct {
	ConnectionID int64  `json:"connection_id" example:"4"`
	Passed       bool   `json:"passed" doc:"Always true: a test that does not pass answers 422 with its class."`
	HealthClass  string `json:"health_class" example:"ok"`
}

type projectConnectionInput struct {
	ConnectionID int64 `path:"connection_id" minimum:"1" doc:"The connection ID."`
}

// fleetConnectionAdmin returns the connection admin, or a 503 when the
// server has no fleet backend or no project plugins.
func fleetConnectionAdmin(d Deps) (*fleet.ConnectionAdmin, error) {
	m, err := fleetManager(d)
	if err != nil {
		return nil, err
	}
	admin := m.ConnectionAdmin()
	if admin == nil {
		return nil, huma.Error503ServiceUnavailable("fleet connections are not configured on this server")
	}
	return admin, nil
}

func errConnectionsNotEnabled() error {
	return huma.Error403Forbidden("Fleet connections are not enabled for this Account Tenant.")
}

// fleetConnectionError maps an error of the connection admin that came
// before any plugin call to a client error with a fixed text: no plugin
// text, address or credential reaches the client. A connection of another
// project or tenant is not found, as a missing one. Other errors are
// returned unchanged and become a 500.
func fleetConnectionError(err error) error {
	switch {
	case errors.Is(err, fleet.ErrConnectionNotFound), errors.Is(err, fleet.ErrProjectNotFound):
		return errProjectNotFound()
	case errors.Is(err, fleet.ErrFeatureRevoked):
		return errConnectionsNotEnabled()
	case errors.Is(err, fleet.ErrPluginNotAllowed), errors.Is(err, fleet.ErrPluginTooOld), errors.Is(err, fleet.ErrCredentialsNotOpened):
		text, status, _ := fleet.ConnectionErrorText(err)
		return huma.NewError(status, text)
	}
	text, status, ok := fleet.ConnectionWriteText(err)
	if !ok {
		// A refusal on the host before the plugin call, such as a missing
		// secret or no live plugin process.
		text, status, ok = fleet.ConnectionRefusalText(err)
	}
	if !ok {
		return err
	}
	if status == http.StatusTooManyRequests {
		// The test limit counts the tests of the last minute.
		return huma.ErrorWithHeaders(huma.NewError(status, text), http.Header{"Retry-After": {"60"}})
	}
	return huma.NewError(status, text)
}

// connectionTestError is the 422 of a test that ran and did not pass: the
// class that the test stores as the health, and the fixed text of the class.
func connectionTestError(res fleet.TestResult, err error) error {
	class := fleet.HealthClass(res, err)
	return huma.Error422UnprocessableEntity(fmt.Sprintf("The connection test did not pass (%s). %s", class, fleet.ConnectionClassText(class)))
}

// connectionSecrets returns each secret or key pair field of fields with
// whether a value is stored, and each other stored secret key as set.
func connectionSecrets(fields []fleet.ConnectionField, stored []string) []projectConnectionSecret {
	out := []projectConnectionSecret{}
	listed := map[string]bool{}
	for _, f := range fields {
		if f.Type != fleet.FieldSecret && f.Type != fleet.FieldKeyPair {
			continue
		}
		listed[f.Key] = true
		out = append(out, projectConnectionSecret{Key: f.Key, Set: slices.Contains(stored, f.Key)})
	}
	for _, k := range stored {
		if !listed[k] {
			out = append(out, projectConnectionSecret{Key: k, Set: true})
		}
	}
	slices.SortFunc(out, func(a, b projectConnectionSecret) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// newProjectFleetConnection shows c. A plugin that this server does not load
// has no field list: the stored secret keys are shown then.
func newProjectFleetConnection(admin *fleet.ConnectionAdmin, c *fleet.Connection) projectFleetConnection {
	// A plugin that is not loaded, or that serves no connection, gives no
	// field list and an error that the admin already logged or that is fixed.
	fields, _ := admin.Fields(c.Plugin)
	settings := c.Settings
	if settings == nil {
		settings = map[string]string{}
	}
	return projectFleetConnection{
		ID: c.ID, Name: c.Name, Plugin: c.Plugin, Settings: settings, Secrets: connectionSecrets(fields, c.SecretKeys),
		HealthClass: c.HealthClass, HealthCheckedAt: c.HealthCheckedAt, Version: c.Version,
	}
}

// listFleetConnections pages by ID: the cursor is the ID of the last
// connection of the page. FLEET_MAX_CONNECTIONS_PER_PROJECT keeps the list
// short, so one read gets all of them.
func listFleetConnections(ctx context.Context, d Deps, p managementtoken.Principal, in *ProjectPageInput) (projectFleetConnectionList, error) {
	admin, err := fleetConnectionAdmin(d)
	if err != nil {
		return projectFleetConnectionList{}, err
	}
	after, ok := decodeIDCursor(in.Cursor)
	if !ok {
		return projectFleetConnectionList{}, errBadCursor()
	}
	all, err := admin.List(ctx, p.TenantID, p.ProjectID)
	if err != nil {
		return projectFleetConnectionList{}, fleetConnectionError(err)
	}
	slices.SortFunc(all, func(a, b *fleet.Connection) int { return cmp.Compare(a.ID, b.ID) })
	limit := int(in.limit())
	out := projectFleetConnectionList{Connections: []projectFleetConnection{}}
	for _, c := range all {
		if c.ID <= after {
			continue
		}
		if len(out.Connections) == limit {
			out.NextCursor = strconv.FormatInt(out.Connections[limit-1].ID, 10)
			break
		}
		out.Connections = append(out.Connections, newProjectFleetConnection(admin, c))
	}
	return out, nil
}

func getFleetConnectionHealth(ctx context.Context, d Deps, p managementtoken.Principal, in *projectConnectionInput) (projectConnectionHealth, error) {
	admin, err := fleetConnectionAdmin(d)
	if err != nil {
		return projectConnectionHealth{}, err
	}
	c, err := admin.Get(ctx, p.TenantID, p.ProjectID, in.ConnectionID)
	if err != nil {
		return projectConnectionHealth{}, fleetConnectionError(err)
	}
	return projectConnectionHealth{ConnectionID: c.ID, HealthClass: c.HealthClass, HealthCheckedAt: c.HealthCheckedAt, Version: c.Version}, nil
}

// testFleetConnection runs the test of the stored values. The admin checks
// the project and the grant again, with no cache, before the test limit and
// the plugin call. An error before the plugin call is a request error; each
// test that reached the plugin and did not pass is a 422 with its class,
// also for an error of the plugin that has the name of a request error.
func testFleetConnection(ctx context.Context, d Deps, p managementtoken.Principal, in *projectConnectionInput) (projectConnectionTest, error) {
	admin, err := fleetConnectionAdmin(d)
	if err != nil {
		return projectConnectionTest{}, err
	}
	ctx, called := fleet.WithJobCall(ctx, 0)
	res, err := admin.TestSavedConnection(ctx, p.TenantID, p.ProjectID, in.ConnectionID)
	switch {
	case err == nil && res.Passed():
		return projectConnectionTest{ConnectionID: in.ConnectionID, Passed: true, HealthClass: "ok"}, nil
	case called() && !res.Passed():
		return projectConnectionTest{}, connectionTestError(res, err)
	}
	return projectConnectionTest{}, fleetConnectionError(err)
}
