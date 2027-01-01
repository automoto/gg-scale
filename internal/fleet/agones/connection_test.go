package agones_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	agonesbackend "github.com/automoto/gg-scale/internal/fleet/agones"
)

const tenantToken = "tok-TENANTMARKER-a1"

// connBackend is a backend with a platform cluster (the fake API) and no
// limit that a test reaches.
func connBackend(t *testing.T) (*agonesbackend.Backend, *fakeAPI) {
	t.Helper()
	platform := &fakeAPI{}
	be, err := agonesbackend.New(agonesbackend.Config{API: platform, Namespace: "platform-ns", ProjectIsolation: true})
	require.NoError(t, err)
	return be, platform
}

func connReq() fleet.AllocationRequest {
	return fleet.AllocationRequest{
		TenantID: 1, ProjectID: 2, Region: "eu",
		Config: map[string]string{"fleet_name": "doomerang"},
		Labels: map[string]string{fleet.ResolutionLabel: "mm_1"},
	}
}

func TestFields_should_be_the_connection_fields_of_the_agones_plugin(t *testing.T) {
	be, _ := connBackend(t)

	keys := []string{}
	for _, f := range be.Fields() {
		keys = append(keys, f.Key+":"+f.Type.String())
	}

	assert.Equal(t, []string{"api_url:url", "namespace:text", "service_account_token:secret", "ca_certificate:certificate"}, keys)
}

func TestFields_should_require_each_field_and_lock_the_address_and_namespace(t *testing.T) {
	be, _ := connBackend(t)

	got := map[string][2]bool{}
	for _, f := range be.Fields() {
		got[f.Key] = [2]bool{f.Required, f.LockedWhileActive}
	}

	assert.Equal(t, map[string][2]bool{
		"api_url":               {true, true},
		"namespace":             {true, true},
		"service_account_token": {true, false},
		"ca_certificate":        {true, false},
	}, got)
}

// Only the namespace cannot change where the client connects: the address
// (api_url) and the TLS trust (ca_certificate) need the token again.
func TestFields_should_mark_only_the_namespace_as_not_an_address(t *testing.T) {
	be, _ := connBackend(t)

	var marked []string
	for _, f := range be.Fields() {
		if f.NotAddress {
			marked = append(marked, f.Key)
		}
	}

	assert.Equal(t, []string{"namespace"}, marked)
}

func TestAllocate_with_a_connection_should_reach_the_cluster_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, platform := connBackend(t)

	_, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), connReq())

	require.NoError(t, err)
	assert.Equal(t, []any{"/apis/allocation.agones.dev/v1/namespaces/tenant-ns/gameserverallocations", 0},
		[]any{c.snapshot()[0].path, platform.createCalls})
}

func TestAllocate_with_a_connection_should_send_the_token_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	_, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), connReq())

	require.NoError(t, err)
	assert.Equal(t, "Bearer "+tenantToken, c.snapshot()[0].auth)
}

func TestAllocate_with_a_connection_should_use_the_namespace_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	req := connReq()
	req.Config["namespace"] = "other-ns"

	alloc, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), req)

	require.NoError(t, err)
	assert.Equal(t, []string{"tenant-ns", "tenant-ns/gs-1"}, []string{c.snapshot()[0].namespace, alloc.BackendRef})
}

func TestAllocate_with_a_connection_should_select_by_fleet_and_region_without_server_keys(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	req := connReq()
	req.Config["selector.ggscale.dev/project"] = "99"
	req.Config["selector.tier"] = "gold"

	_, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), req)

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"agones.dev/fleet": "doomerang", "ggscale.region": "eu", "tier": "gold"}, c.snapshot()[0].selector)
}

func TestAllocate_with_a_connection_should_label_the_server_with_the_connection_and_project(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	req := connReq()
	req.Labels[agonesbackend.ConnectionLabel] = "1"

	_, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), req)

	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		fleet.ResolutionLabel:         "mm_1",
		agonesbackend.ConnectionLabel: "9",
		agonesbackend.ProjectLabel:    "2",
	}, c.snapshot()[0].labels)
}

func TestAllocate_should_refuse_a_connection_of_another_project(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	req := connReq()
	req.ProjectID = 3

	_, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), req)

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionPlugin), len(c.snapshot())})
}

func TestDeallocate_with_a_connection_should_delete_in_the_namespace_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	err := be.Deallocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "tenant-ns/gs-1")

	require.NoError(t, err)
	assert.Equal(t, []string{"DELETE", "tenant-ns"}, []string{c.snapshot()[0].method, c.snapshot()[0].namespace})
}

func TestDeallocate_with_a_connection_should_refuse_a_reference_in_another_namespace(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	err := be.Deallocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "kube-system/gs-1")

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionPlugin), len(c.snapshot())})
}

func TestStatus_with_a_connection_should_read_the_server_in_the_namespace_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	status, err := be.Status(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "gs-1")

	require.NoError(t, err)
	assert.Equal(t, []any{fleet.StatusAllocated, "tenant-ns"}, []any{status, c.snapshot()[0].namespace})
}

func TestStatus_with_a_connection_should_read_a_missing_server_as_shut_down(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	status, err := be.Status(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "tenant-ns/gone")

	require.NoError(t, err)
	assert.Equal(t, fleet.StatusShutdown, status)
}

func TestWatch_with_a_connection_should_stream_the_states_of_the_server(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ch, err := be.Watch(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "tenant-ns/gs-1")
	require.NoError(t, err)
	first := <-ch

	assert.Equal(t, []any{fleet.StatusReady, "tenant-ns"}, []any{first.Status, c.snapshot()[0].namespace})
}

func TestHealthCheck_with_a_connection_should_ask_the_cluster_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	err := be.HealthCheck(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"))

	require.NoError(t, err)
	assert.Equal(t, []string{"/version", "Bearer " + tenantToken}, []string{c.snapshot()[0].path, c.snapshot()[0].auth})
}

func TestCleanupResolution_with_a_connection_should_select_by_connection_project_and_resolution(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	err := be.CleanupResolution(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 2, "mm_1", map[string]string{"namespace": "other-ns"})

	require.NoError(t, err)
	list := c.snapshot()[0]
	assert.Equal(t, []string{"tenant-ns", agonesbackend.ConnectionLabel + "=9," + agonesbackend.ProjectLabel + "=2," + fleet.ResolutionLabel + "=mm_1"},
		[]string{list.namespace, list.query})
}

func TestCleanupResolution_with_a_connection_should_delete_the_found_servers(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	err := be.CleanupResolution(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 2, "mm_1", nil)

	require.NoError(t, err)
	assert.Equal(t, "/apis/agones.dev/v1/namespaces/tenant-ns/gameservers/gs-2", c.snapshot()[1].path)
}

func TestCleanupResolution_should_refuse_a_connection_of_another_project(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	err := be.CleanupResolution(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 3, "mm_1", nil)

	assert.Equal(t, []any{true, 0}, []any{errors.Is(err, fleet.ErrConnectionPlugin), len(c.snapshot())})
}

func TestListServers_with_a_connection_should_list_the_servers_of_the_connection(t *testing.T) {
	c := newCluster(t)
	platform := &fakeAPI{}
	be, err := agonesbackend.New(agonesbackend.Config{API: platform, Namespace: "platform-ns"})
	require.NoError(t, err)

	servers, err := be.ListServers(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"))

	require.NoError(t, err)
	assert.Equal(t, []fleet.RunningServer{{BackendRef: "tenant-ns/gs-2", Label: "mm_1", Status: fleet.StatusReady}}, servers)
}

func TestListServers_with_a_connection_should_select_the_labelled_servers_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	_, err := be.ListServers(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"))

	require.NoError(t, err)
	assert.Equal(t, agonesbackend.ConnectionLabel+"=9,"+agonesbackend.ProjectLabel+"=2,"+fleet.ResolutionLabel, c.snapshot()[0].query)
}

func TestTestConnection_should_report_a_working_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	got, err := be.TestConnection(t.Context(), connTo(c, 0, 0, tenantToken, "tenant-ns"))

	require.NoError(t, err)
	assert.Equal(t, fleet.TestResult{Reachable: true, CredentialsOK: true}, got)
}

func TestTestConnection_should_check_each_permission_in_the_namespace_of_the_connection(t *testing.T) {
	c := newCluster(t)
	be, _ := connBackend(t)

	_, err := be.TestConnection(t.Context(), connTo(c, 0, 0, tenantToken, "tenant-ns"))

	require.NoError(t, err)
	namespaces := []string{}
	for _, r := range c.snapshot() {
		if strings.HasSuffix(r.path, "selfsubjectaccessreviews") {
			namespaces = append(namespaces, r.namespace)
		}
	}
	assert.Equal(t, []string{"tenant-ns", "tenant-ns", "tenant-ns", "tenant-ns", "tenant-ns"}, namespaces)
}

func TestTestConnection_should_name_the_missing_permissions_from_the_fixed_list(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) {
		c.denied["create gameserverallocations.allocation.agones.dev"] = true
		c.denied["watch gameservers.agones.dev"] = true
	})
	be, _ := connBackend(t)

	got, err := be.TestConnection(t.Context(), connTo(c, 0, 0, tenantToken, "tenant-ns"))

	require.NoError(t, err)
	assert.Equal(t, []string{"create gameserverallocations.allocation.agones.dev", "watch gameservers.agones.dev"}, got.MissingPermissions)
}

func TestPermissionNames_should_be_the_five_permissions_of_a_game_server_start(t *testing.T) {
	assert.Equal(t, []string{
		"create gameserverallocations.allocation.agones.dev",
		"get gameservers.agones.dev",
		"list gameservers.agones.dev",
		"watch gameservers.agones.dev",
		"delete gameservers.agones.dev",
	}, agonesbackend.PermissionNames())
}

func TestTestConnection_should_refuse_a_missing_connection(t *testing.T) {
	be, _ := connBackend(t)

	_, err := be.TestConnection(t.Context(), nil)

	assert.ErrorIs(t, err, fleet.ErrConnectionPlugin)
}

// The class of each answer of the cluster, and no text of the cluster in the
// error.
func TestConnection_errors_should_have_the_class_of_the_answer(t *testing.T) {
	cases := []struct {
		name string
		code int
		want *fleet.ConnectionError
	}{
		{"should_read_401_as_credentials", 401, fleet.ErrConnectionCredentials},
		{"should_read_403_as_permissions", 403, fleet.ErrConnectionPermissions},
		{"should_read_500_as_plugin", 500, fleet.ErrConnectionPlugin},
		{"should_read_503_as_unreachable", 503, fleet.ErrConnectionUnreachable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			c.set(func(c *cluster) { c.fail = tc.code })
			be, _ := connBackend(t)

			err := be.HealthCheck(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"))

			assert.Equal(t, tc.want, classOf(err))
		})
	}
}

// classOf returns the connection error in the chain of err, or nil.
func classOf(err error) *fleet.ConnectionError {
	var ce *fleet.ConnectionError
	if errors.As(err, &ce) {
		return ce
	}
	return nil
}

func TestConnection_errors_should_not_hold_text_of_the_cluster_or_the_token(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) { c.fail = 500 })
	be, _ := connBackend(t)
	conn := connTo(c, 9, 1, tenantToken, "tenant-ns")
	ctx := t.Context()
	errs := []error{be.HealthCheck(ctx, conn), be.Deallocate(ctx, conn, 1, "gs-1")}
	_, err := be.Allocate(ctx, conn, connReq())
	errs = append(errs, err)
	_, err = be.Status(ctx, conn, 1, "gs-1")
	errs = append(errs, err)
	_, err = be.ListServers(ctx, conn)
	errs = append(errs, err)
	errs = append(errs, be.CleanupResolution(ctx, conn, 2, "mm_1", nil))
	_, err = be.TestConnection(ctx, conn)
	errs = append(errs, err)

	text := ""
	for _, e := range errs {
		require.Error(t, e)
		text += e.Error() + "\n"
	}
	assert.Equal(t, []bool{false, false}, []bool{strings.Contains(text, testMarker), strings.Contains(text, tenantToken)}, text)
}

func TestWatch_with_a_connection_should_not_pass_on_the_text_of_a_watch_error(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) { c.fail = 500 })
	be, _ := connBackend(t)

	_, err := be.Watch(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "gs-1")

	require.Error(t, err)
	assert.NotContains(t, err.Error(), testMarker)
}

func TestHealthCheck_with_a_connection_should_end_at_the_deadline_of_the_context(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) { c.hang = true })
	be, _ := connBackend(t)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()

	err := be.HealthCheck(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"))

	assert.Equal(t, []any{true, true}, []any{errors.Is(err, fleet.ErrConnectionTimeout), time.Since(start) < 5*time.Second})
}

// The platform cluster and a connection never share a client: each call goes
// to its own cluster only.
func TestBackend_should_keep_platform_and_connection_calls_apart(t *testing.T) {
	c := newCluster(t)
	be, platform := connBackend(t)
	platform.createResult = allocatedResult("gs-p", "10.0.0.1", 7000)
	ctx := t.Context()

	_, platformErr := be.Allocate(ctx, nil, connReq())
	_, connErr := be.Allocate(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"), connReq())

	require.NoError(t, platformErr)
	require.NoError(t, connErr)
	assert.Equal(t, []any{1, "platform-ns", 2}, []any{platform.createCalls, platform.lastNamespace, len(c.snapshot())})
}

func TestBackend_without_a_platform_cluster_should_refuse_a_call_without_a_connection(t *testing.T) {
	be, err := agonesbackend.New(agonesbackend.Config{NoPlatform: true})
	require.NoError(t, err)

	_, err = be.Allocate(t.Context(), nil, connReq())

	assert.ErrorIs(t, err, fleet.ErrNoPlatformDefault)
}

func TestBackend_without_a_platform_cluster_should_serve_a_connection(t *testing.T) {
	c := newCluster(t)
	be, err := agonesbackend.New(agonesbackend.Config{NoPlatform: true})
	require.NoError(t, err)

	_, err = be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), connReq())

	assert.NoError(t, err)
}

// Calls of two connections at the same time each reach their own cluster
// with their own token.
func TestBackend_concurrent_calls_should_each_use_their_own_connection(t *testing.T) {
	a, b := newCluster(t), newCluster(t)
	be, _ := connBackend(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			version := int64(i%3 + 1)
			_ = be.HealthCheck(t.Context(), connTo(a, 1, version, "tok-A", "ns-a"))
			_ = be.HealthCheck(t.Context(), connTo(b, 2, version, "tok-B", "ns-b"))
		}()
	}
	wg.Wait()

	auth := map[string]bool{}
	for _, r := range a.snapshot() {
		auth["a "+r.auth] = true
	}
	for _, r := range b.snapshot() {
		auth["b "+r.auth] = true
	}
	assert.Equal(t, map[string]bool{"a Bearer tok-A": true, "b Bearer tok-B": true}, auth)
}
