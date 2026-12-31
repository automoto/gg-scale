package plugin

import (
	"context"
	"testing"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/fleet/agones"
)

type listAPI struct {
	agones.API
	selectors []string
}

func (a *listAPI) ListGameServers(_ context.Context, _, selector string) (*agonesv1.GameServerList, error) {
	a.selectors = append(a.selectors, selector)
	return &agonesv1.GameServerList{Items: []agonesv1.GameServer{{
		ObjectMeta: metav1.ObjectMeta{Name: "gs-1", Labels: map[string]string{fleet.ResolutionLabel: "mm_1"}},
		Status:     agonesv1.GameServerStatus{State: agonesv1.GameServerStateReady},
	}}}, nil
}

func (*listAPI) DeleteGameServer(context.Context, string, string, metav1.DeleteOptions) error {
	return nil
}

func TestPlugin_agones_with_project_isolation_should_find_the_servers_of_the_project(t *testing.T) {
	api := &listAPI{}
	b, err := agones.New(agones.Config{API: api, Namespace: "games", ProjectIsolation: true})
	require.NoError(t, err)
	client := pluginClient(t, b)

	err = client.CleanupResolution(t.Context(), nil, 7, "mm_1", nil)
	require.NoError(t, err)
	servers, err := client.ListServers(t.Context(), nil)

	require.NoError(t, err)
	assert.Equal(t, []fleet.RunningServer{{BackendRef: "games/gs-1", Label: "mm_1", Status: fleet.StatusReady}}, servers)
	assert.Contains(t, api.selectors[0], agones.ProjectLabel+"=7")
}

func TestPlugin_ListServers_should_be_optional(t *testing.T) {
	_, err := pluginClient(t, struct{ fleet.Backend }{}).ListServers(t.Context(), nil)

	assert.ErrorIs(t, err, fleet.ErrUnsupported)
}

type statusBackend struct {
	fleet.Backend
	status fleet.Status
}

func (b statusBackend) Status(context.Context, *fleet.Connection, fleet.AllocationID, string) (fleet.Status, error) {
	return b.status, nil
}

// The cleanup job stops a server that has ended.
func TestPlugin_Status_should_not_read_an_unknown_state_as_the_end(t *testing.T) {
	_, unknown := pluginClient(t, statusBackend{status: 99}).Status(t.Context(), nil, 1, "ref")
	ended, err := pluginClient(t, statusBackend{status: fleet.StatusShutdown}).Status(t.Context(), nil, 1, "ref")

	require.NoError(t, err)
	assert.Equal(t, fleet.StatusShutdown, ended)
	assert.ErrorContains(t, unknown, "unknown status")
}

func pluginClient(t *testing.T, b fleet.Backend) *grpcClient {
	t.Helper()
	client, cleanup := dialBufconn(t, b)
	t.Cleanup(cleanup)
	return client
}
