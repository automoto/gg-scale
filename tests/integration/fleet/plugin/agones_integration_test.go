//go:build integration

package plugin_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetbuild "github.com/automoto/gg-scale/internal/fleet/build"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

const fakeClusterToken = "fake-cluster-token"

// fakeCluster is the part of the Kubernetes API that the Agones plugin
// calls. It records each request so a test can check what reached it.
type fakeCluster struct {
	mu          sync.Mutex
	auth        []string
	allocations []recordedAllocation
	deletes     []string
	selectors   []string
}

type recordedAllocation struct {
	namespace string
	selector  map[string]string
}

func (c *fakeCluster) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"major": "1", "minor": "30", "gitVersion": "v1.30.0"})
	})
	mux.HandleFunc("POST /apis/allocation.agones.dev/v1/namespaces/{ns}/gameserverallocations", c.allocate)
	mux.HandleFunc("GET /apis/agones.dev/v1/namespaces/{ns}/gameservers/{name}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, gameServer(r.PathValue("name"), agonesv1.GameServerStateAllocated, nil))
	})
	mux.HandleFunc("DELETE /apis/agones.dev/v1/namespaces/{ns}/gameservers/{name}", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.deletes = append(c.deletes, r.PathValue("ns")+"/"+r.PathValue("name"))
		c.mu.Unlock()
		writeJSON(w, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess})
	})
	mux.HandleFunc("GET /apis/agones.dev/v1/namespaces/{ns}/gameservers", c.listOrWatch)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.auth = append(c.auth, r.Header.Get("Authorization"))
		c.mu.Unlock()
		mux.ServeHTTP(w, r)
	})
}

func (c *fakeCluster) allocate(w http.ResponseWriter, r *http.Request) {
	var gsa allocationv1.GameServerAllocation
	if err := json.NewDecoder(r.Body).Decode(&gsa); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	c.allocations = append(c.allocations, recordedAllocation{
		namespace: r.PathValue("ns"),
		selector:  gsa.Spec.Selectors[0].MatchLabels,
	})
	c.mu.Unlock()
	gsa.TypeMeta = metav1.TypeMeta{Kind: "GameServerAllocation", APIVersion: "allocation.agones.dev/v1"}
	gsa.Status = allocationv1.GameServerAllocationStatus{
		State:          allocationv1.GameServerAllocationAllocated,
		GameServerName: "gs-1",
		Address:        "10.0.0.1",
		Ports:          []agonesv1.GameServerStatusPort{{Name: "default", Port: 7777}},
	}
	writeJSON(w, gsa)
}

func (c *fakeCluster) listOrWatch(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("watch") == "true" {
		w.Header().Set("Content-Type", "application/json")
		for _, state := range []agonesv1.GameServerState{agonesv1.GameServerStateReady, agonesv1.GameServerStateShutdown} {
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "MODIFIED", "object": gameServer("gs-1", state, nil)})
			w.(http.Flusher).Flush()
		}
		return
	}
	c.mu.Lock()
	c.selectors = append(c.selectors, r.URL.Query().Get("labelSelector"))
	c.mu.Unlock()
	writeJSON(w, agonesv1.GameServerList{
		TypeMeta: metav1.TypeMeta{Kind: "GameServerList", APIVersion: "agones.dev/v1"},
		Items: []agonesv1.GameServer{
			gameServer("gs-2", agonesv1.GameServerStateReady, map[string]string{fleet.ResolutionLabel: "mm_1"}),
		},
	})
}

func (c *fakeCluster) snapshot() fakeCluster {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fakeCluster{
		auth:        append([]string(nil), c.auth...),
		allocations: append([]recordedAllocation(nil), c.allocations...),
		deletes:     append([]string(nil), c.deletes...),
		selectors:   append([]string(nil), c.selectors...),
	}
}

func gameServer(name string, state agonesv1.GameServerState, labels map[string]string) agonesv1.GameServer {
	return agonesv1.GameServer{
		TypeMeta:   metav1.TypeMeta{Kind: "GameServer", APIVersion: "agones.dev/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "games", Labels: labels},
		Spec:       agonesv1.GameServerSpec{Ports: []agonesv1.GameServerPort{{Name: "default", Protocol: corev1.ProtocolUDP}}},
		Status:     agonesv1.GameServerStatus{State: state},
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// buildAgonesPlugin compiles cmd/ggscale-fleet-agones into a new temp
// directory and returns the directory.
func buildAgonesPlugin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "ggscale-fleet-agones"), "github.com/automoto/gg-scale/cmd/ggscale-fleet-agones")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build agones plugin: %s", out)
	return dir
}

// TestAgonesPlugin_through_the_server_host starts the built plugin binary
// with the server builder and the real plugin host, against a fake
// Kubernetes API. The cluster values reach the plugin only through the
// environment that the server builds for it.
func TestAgonesPlugin_through_the_server_host(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	cluster := &fakeCluster{}
	srv := httptest.NewTLSServer(cluster.handler())
	t.Cleanup(srv.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	backend, err := fleetbuild.New(fleetbuild.Config{
		Backend:                "plugin:agones",
		PluginDir:              buildAgonesPlugin(t),
		AgonesNS:               "games",
		AgonesProjectIsolation: true,
		K3sAPIURL:              srv.URL,
		K3sSAToken:             fakeClusterToken,
		K3sCACertB64:           base64.StdEncoding.EncodeToString(caPEM),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if c, ok := backend.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	})
	ctx := t.Context()

	alloc, err := backend.Allocate(ctx, nil, fleet.AllocationRequest{
		TenantID: 1, ProjectID: 7, Region: "eu",
		Config: map[string]string{"fleet_name": "doomerang", "namespace": "other"},
		Labels: map[string]string{fleet.ResolutionLabel: "mm_1"},
	})
	require.NoError(t, err)

	t.Run("should_name_the_backend_plugin_agones", func(t *testing.T) {
		assert.Equal(t, "plugin:agones", backend.Name())
	})
	t.Run("should_return_the_address_of_the_allocated_server", func(t *testing.T) {
		assert.Equal(t, "10.0.0.1:7777", alloc.Address)
	})
	t.Run("should_return_the_protocol_of_the_allocated_server", func(t *testing.T) {
		assert.Equal(t, "udp", alloc.Protocol)
	})
	t.Run("should_name_the_server_namespace_in_the_reference", func(t *testing.T) {
		assert.Equal(t, "games/gs-1", alloc.BackendRef)
	})
	t.Run("should_allocate_in_the_server_namespace_when_isolation_is_on", func(t *testing.T) {
		assert.Equal(t, "games", cluster.snapshot().allocations[0].namespace)
	})
	t.Run("should_select_the_servers_of_the_project_fleet_and_region", func(t *testing.T) {
		assert.Equal(t, map[string]string{
			"agones.dev/fleet":    "doomerang",
			"ggscale.region":      "eu",
			"ggscale.dev/project": "7",
		}, cluster.snapshot().allocations[0].selector)
	})
	t.Run("should_send_the_cluster_token_from_the_server_settings", func(t *testing.T) {
		assert.Contains(t, cluster.snapshot().auth, "Bearer "+fakeClusterToken)
	})
	t.Run("should_read_the_status_of_the_server", func(t *testing.T) {
		status, err := backend.Status(ctx, nil, alloc.ID, alloc.BackendRef)

		require.NoError(t, err)
		assert.Equal(t, fleet.StatusAllocated, status)
	})
	t.Run("should_stream_the_states_of_the_server", func(t *testing.T) {
		watchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		ch, err := backend.Watch(watchCtx, nil, alloc.ID, alloc.BackendRef)
		require.NoError(t, err)

		var got []fleet.Status
		for upd := range ch {
			got = append(got, upd.Status)
		}

		assert.Equal(t, []fleet.Status{fleet.StatusReady, fleet.StatusShutdown}, got)
	})
	t.Run("should_pass_the_health_check", func(t *testing.T) {
		assert.NoError(t, backend.HealthCheck(ctx, nil))
	})
	t.Run("should_delete_the_server_on_deallocate", func(t *testing.T) {
		require.NoError(t, backend.Deallocate(ctx, nil, alloc.ID, alloc.BackendRef))

		assert.Contains(t, cluster.snapshot().deletes, "games/gs-1")
	})
	t.Run("should_clean_up_the_servers_of_the_resolution_and_project", func(t *testing.T) {
		cleaner, ok := backend.(fleet.ResolutionCleaner)
		require.True(t, ok)

		require.NoError(t, cleaner.CleanupResolution(ctx, nil, 7, "mm_1", nil))

		snap := cluster.snapshot()
		assert.Equal(t, fleet.ResolutionLabel+"=mm_1,ggscale.dev/project=7", snap.selectors[len(snap.selectors)-1])
		assert.Contains(t, snap.deletes, "games/gs-2")
	})
	t.Run("should_list_the_labelled_servers_of_the_namespace", func(t *testing.T) {
		lister, ok := backend.(fleet.ServerLister)
		require.True(t, ok)

		servers, err := lister.ListServers(ctx, nil)

		require.NoError(t, err)
		assert.Equal(t, []fleet.RunningServer{{BackendRef: "games/gs-2", Label: "mm_1", Status: fleet.StatusReady}}, servers)
	})
}

// The Agones plugin does not serve project connections yet. The host must
// refuse each call with a connection before it reaches the plugin, so no
// request of a tenant reaches the cluster of the platform.
func TestAgonesPlugin_should_refuse_each_call_with_a_connection_on_the_host(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	cluster := &fakeCluster{}
	srv := httptest.NewTLSServer(cluster.handler())
	t.Cleanup(srv.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	backend, err := fleetbuild.New(fleetbuild.Config{
		Backend:                "plugin:agones",
		PluginDir:              buildAgonesPlugin(t),
		AgonesNS:               "games",
		AgonesProjectIsolation: true,
		K3sAPIURL:              srv.URL,
		K3sSAToken:             fakeClusterToken,
		K3sCACertB64:           base64.StdEncoding.EncodeToString(caPEM),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if c, ok := backend.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	})
	ctx := t.Context()
	conn := &fleet.Connection{ID: 9, Version: 1, TenantID: 1, ProjectID: 7, Secrets: fleet.Secrets{"token": "tok-AGONESMARKER"}}
	before := len(cluster.snapshot().auth)
	calls := map[string]func() error{
		"allocate": func() error {
			_, err := backend.Allocate(ctx, conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 7, Config: map[string]string{"fleet_name": "doomerang"}})
			return err
		},
		"deallocate": func() error { return backend.Deallocate(ctx, conn, 1, "games/gs-1") },
		"status": func() error {
			_, err := backend.Status(ctx, conn, 1, "games/gs-1")
			return err
		},
		"watch": func() error {
			_, err := backend.Watch(ctx, conn, 1, "games/gs-1")
			return err
		},
		"health check": func() error { return backend.HealthCheck(ctx, conn) },
		"cleanup": func() error {
			return backend.(fleet.ResolutionCleaner).CleanupResolution(ctx, conn, 7, "mm_1", nil)
		},
		"list": func() error {
			_, err := backend.(fleet.ServerLister).ListServers(ctx, conn)
			return err
		},
		"test connection": func() error {
			_, err := backend.(fleet.ConnectionBackend).TestConnection(ctx, conn)
			return err
		},
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, call(), fleetplugin.ErrCannotServeConnections)
		})
	}

	assert.Equal(t, before, len(cluster.snapshot().auth), "a call with a connection reached the cluster")
}

// TestAgonesPlugin_should_not_start_without_project_isolation_in_its_settings
// checks that the plugin refuses to run with no AGONES_PROJECT_ISOLATION
// value, so a missing value cannot turn isolation off.
func TestAgonesPlugin_should_not_start_without_project_isolation_in_its_settings(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	dir := buildAgonesPlugin(t)
	cmd := exec.Command(filepath.Join(dir, "ggscale-fleet-agones"))
	cmd.Env = []string{"GGSCALE_FLEET_PLUGIN=ggscale-v1"}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case <-done:
		assert.Contains(t, out.String(), "AGONES_PROJECT_ISOLATION")
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("plugin did not stop without AGONES_PROJECT_ISOLATION")
	}
}

const startToken = "start-token-marker"

// startError starts the Agones plugin in dir through the server builder
// with c and returns the start error.
func startError(t *testing.T, dir string, c fleetbuild.Config) error {
	t.Helper()
	c.Backend = "plugin:agones"
	c.PluginDir = dir
	c.AgonesNS = "games"
	c.AgonesProjectIsolation = true
	backend, err := fleetbuild.New(c)
	if err == nil {
		t.Cleanup(func() { _ = backend.(interface{ Close() error }).Close() })
	}
	return err
}

func TestAgonesPlugin_start_errors_should_name_the_cause(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	cases := []struct {
		name string
		cfg  fleetbuild.Config
		want string
	}{
		{"should_name_a_bad_k3s_url", fleetbuild.Config{K3sAPIURL: "not a url", K3sSAToken: startToken, K3sCACertB64: "Y2E="}, "K3S_API_URL is not a valid URL"},
		{"should_name_a_missing_kubeconfig", fleetbuild.Config{AgonesKubecfg: "/does/not/exist/kubeconfig"}, "/does/not/exist/kubeconfig"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := startError(t, buildAgonesPlugin(t), tc.cfg)

			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "not compiled for this architecture")
		})
	}
}

func TestAgonesPlugin_start_error_should_name_a_missing_isolation_setting(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}

	_, err := fleetplugin.Launch(fleetplugin.LaunchConfig{Dir: buildAgonesPlugin(t), Name: "agones"})

	assert.ErrorContains(t, err, "AGONES_PROJECT_ISOLATION must be set")
}

func TestAgonesPlugin_start_error_should_not_show_a_secret(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}

	err := startError(t, buildAgonesPlugin(t), fleetbuild.Config{K3sAPIURL: "https://alice:s3cretpw@", K3sSAToken: startToken, K3sCACertB64: "Y2E="})

	require.Error(t, err)
	assert.Equal(t, []bool{false, false, false},
		[]bool{strings.Contains(err.Error(), "alice"), strings.Contains(err.Error(), "s3cretpw"), strings.Contains(err.Error(), startToken)})
}

// With only the two service values, the plugin tries the in-cluster config
// and stops at the service account token file, which a test host has not.
func TestAgonesPlugin_should_try_the_in_cluster_config_with_the_service_values(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	dir := buildAgonesPlugin(t) // before HOME changes: the build needs the module cache
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", t.TempDir())

	err := startError(t, dir, fleetbuild.Config{})

	assert.ErrorContains(t, err, "serviceaccount")
}
