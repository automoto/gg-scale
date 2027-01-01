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
// They are not MCP tools. Each needs the fleet switch, the dedicated_servers
// and fleet_connections grants, the fleet_connections:read scope, and the
// (fleet_connection, read) pair of the creator, which is the pair of that
// scope.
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
				"Needs FEATURE_FLEET_ENABLED and the dedicated_servers and fleet_connections feature grants. This operation is not an MCP tool.",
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
				"A connection of another Game Project answers 404, as a missing one does. This operation is not an MCP tool.",
		},
		handler: projectHandler(getFleetConnectionHealth),
	},
	{
		tool:  "test_fleet_connection",
		scope: managementtoken.ScopeFleetConnectionsRead,
		fleet: true, connections: true, noTool: true,
		op: huma.Operation{
			Method: http.MethodPost, Path: "/v1/project/fleet-connections/{connection_id}/test", OperationID: "testProjectFleetConnection",
			Summary: "Test a fleet connection",
			Description: "Tests the stored values of one fleet connection against its backend and stores the result as its health. " +
				"Answers 422 with the class of the failure when the test does not pass, 429 when the Game Project used its tests of this " +
				"minute (FLEET_CONNECTION_TESTS_PER_MINUTE), 409 when the connection has too many calls in progress, and 404 for a " +
				"connection of another Game Project. This operation is not an MCP tool.",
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

// fleetConnectionError maps the errors of the connection admin to client
// errors with a fixed text: no plugin text, address or credential reaches
// the client. A connection of another project or tenant is not found, as a
// missing one. Other errors are returned unchanged and become a 500.
func fleetConnectionError(err error) error {
	switch {
	case errors.Is(err, fleet.ErrConnectionNotFound), errors.Is(err, fleet.ErrProjectNotFound):
		return errProjectNotFound()
	case errors.Is(err, fleet.ErrFeatureRevoked):
		return errConnectionsNotEnabled()
	case errors.Is(err, fleet.ErrConnectionTestFailed):
		return huma.Error422UnprocessableEntity("The connection test did not pass.")
	case errors.Is(err, fleet.ErrConnectionTestLimit):
		// The test limit counts the tests of the last minute.
		return huma.ErrorWithHeaders(
			huma.Error429TooManyRequests("Too many connection tests in this Game Project. Wait a minute and try again."),
			http.Header{"Retry-After": {"60"}})
	case errors.Is(err, fleet.ErrConnectionBusy):
		return huma.Error409Conflict("The connection has too many calls in progress. Try again later.")
	case errors.Is(err, fleet.ErrPluginNotAllowed):
		return huma.Error503ServiceUnavailable("the fleet backend is not available")
	}
	return err
}

// failedConnectionTest returns the fixed error of a test that ran and did
// not pass, or nil when it passed or did not run. The class is the one that
// the test stores as the health.
func failedConnectionTest(res fleet.TestResult, err error) *fleet.ConnectionError {
	var ce *fleet.ConnectionError
	switch {
	case err == nil && res.Passed():
		return nil
	case err == nil && !res.Reachable:
		return fleet.ErrConnectionUnreachable
	case err == nil && !res.CredentialsOK:
		return fleet.ErrConnectionCredentials
	case err == nil:
		return fleet.ErrConnectionPermissions
	case errors.Is(err, context.DeadlineExceeded):
		return fleet.ErrConnectionTimeout
	case errors.As(err, &ce):
		return ce
	}
	return nil
}

// connectionTestError is the 422 of a test that did not pass: the class and
// its fixed text only.
func connectionTestError(ce *fleet.ConnectionError) error {
	return huma.Error422UnprocessableEntity(fmt.Sprintf("The connection test did not pass (%s). %s", ce.Class(), ce.Error()))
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
// the plugin call.
func testFleetConnection(ctx context.Context, d Deps, p managementtoken.Principal, in *projectConnectionInput) (projectConnectionTest, error) {
	admin, err := fleetConnectionAdmin(d)
	if err != nil {
		return projectConnectionTest{}, err
	}
	res, err := admin.TestSavedConnection(ctx, p.TenantID, p.ProjectID, in.ConnectionID)
	if failed := failedConnectionTest(res, err); failed != nil {
		return projectConnectionTest{}, connectionTestError(failed)
	}
	if err != nil {
		return projectConnectionTest{}, fleetConnectionError(err)
	}
	return projectConnectionTest{ConnectionID: in.ConnectionID, Passed: true, HealthClass: "ok"}, nil
}
