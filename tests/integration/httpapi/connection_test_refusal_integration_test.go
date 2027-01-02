//go:build integration

// e2e:bucket b

package httpapi_test

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/tests/integration/internal/testgrants"
)

// refusingConnPlugin is a project plugin whose host refuses each connection
// test before it sends a request to the plugin process: it notes no plugin
// call, as the host does for a missing secret or for no live plugin.
type refusingConnPlugin struct {
	isolationConnPlugin
	err error
}

func (p refusingConnPlugin) NotesPluginCalls() {}

func (p refusingConnPlugin) TestConnection(context.Context, *fleet.Connection) (fleet.TestResult, error) {
	return fleet.TestResult{}, p.err
}

// refusalWorld serves the API with one connection of the refusing plugin.
func refusalWorld(t *testing.T, refusal error) (*isolationWorld, int64) {
	t.Helper()
	c := startCluster(t)
	w := &isolationWorld{t: t, c: c}
	srv, _ := newFullStackServerWith(t, c, func(d *httpapi.Deps) {
		w.owner = w.side(d.RBAC, "owner", 0)
		d.Limiter = branchAllowAllLimiter{}
		d.ManagementAPIEnabled = true
		d.ManagementTokenRatePerSecond = 1000
		d.ManagementTokenBurst = 1000
		d.ControlPanel.FleetEnabled = true
		key := make([]byte, 32)
		_, err := rand.Read(key)
		require.NoError(t, err)
		cipher, err := secretseal.NewDataCipher(key)
		require.NoError(t, err)
		w.conns, err = fleet.NewConnectionStore(d.Pool, cipher)
		require.NoError(t, err)
		backends := map[string]fleet.Backend{"plugin:fakeconn": refusingConnPlugin{err: refusal}}
		admin := fleet.NewConnectionAdmin(w.conns, fleet.ConnectionAdminOptions{Plugins: backends, Grants: d.RBAC})
		d.Fleet = fleet.NewManager(fleet.NewPostgresStore(d.Pool), fleet.NewPostgresFleetStore(d.Pool, nil), isolationFleetBackend{},
			fleet.ManagerOptions{MaxCapacity: 5, Grants: testgrants.Allow{}, ProjectBackends: backends, Connections: w.conns, ConnectionAdmin: admin})
	})
	w.url = srv.URL
	conn, err := w.conns.Create(db.WithTenant(context.Background(), w.owner.tenantID), w.owner.tenantID, fleet.ConnectionCreate{
		ProjectID: w.owner.projectID, Name: "refused", Plugin: "fakeconn", Secrets: fleet.Secrets{"token": "tok-REFUSALMARKER-3b7e"},
	})
	require.NoError(t, err)
	return w, conn.ID
}

// A test that the host refuses before any plugin call gets a fixed status
// and text, not a 500: a missing secret is a 422 with the text of its class,
// and no live plugin is a 503, as the control panel answers.
func TestTestFleetConnection_should_answer_a_refusal_on_the_host_with_a_fixed_status(t *testing.T) {
	cases := map[string]struct {
		refusal error
		status  int
		text    string
	}{
		"missing secret": {fleet.ErrConnectionSecretMissing, http.StatusUnprocessableEntity, fleet.ErrConnectionSecretMissing.Error()},
		"no live plugin": {errors.New("fleet plugin: no live plugin process"), http.StatusServiceUnavailable, "the fleet backend is not available"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			w, id := refusalWorld(t, c.refusal)

			// Act
			status, body := w.send(http.MethodPost, "/v1/project/fleet-connections/"+strconv.FormatInt(id, 10)+"/test", w.owner.mgmt, "", nil, nil)

			// Assert
			assert.Equal(t, []any{c.status, true}, []any{status, strings.Contains(body, c.text)}, body)
		})
	}
}
