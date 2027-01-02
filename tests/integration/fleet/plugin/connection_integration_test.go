//go:build integration

package plugin_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

const connectionMarker = "tok-CONNMARKER-e5d0"

// callLine is one line of the call log of the example plugin.
type callLine struct {
	Call              string `json:"call"`
	ConnectionID      int64  `json:"connection_id"`
	ConnectionVersion int64  `json:"connection_version"`
	SecretInEnv       bool   `json:"secret_in_env"`
}

// readCalls returns the lines of the call log and its whole text. A missing
// file is an empty log.
func readCalls(t *testing.T, path string) ([]callLine, string) {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- test temp file
	if errors.Is(err, os.ErrNotExist) {
		return nil, ""
	}
	require.NoError(t, err)
	var out []callLine
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		var l callLine
		require.NoError(t, json.Unmarshal(sc.Bytes(), &l))
		out = append(out, l)
	}
	return out, string(raw)
}

func testConnection(apiURL string) *fleet.Connection {
	return &fleet.Connection{
		ID: 9, Version: 3, TenantID: 1, ProjectID: 2,
		Settings: map[string]string{"api_url": apiURL},
		Secrets:  fleet.Secrets{"token": connectionMarker},
	}
}

// exampleSupervisor starts the example plugin with a call log. env holds
// more values for the plugin.
func exampleSupervisor(t *testing.T, logger *slog.Logger, env ...string) (*fleetplugin.Supervisor, string) {
	t.Helper()
	callLog := filepath.Join(t.TempDir(), "calls.jsonl")
	sup, err := fleetplugin.NewSupervisor(fleetplugin.SupervisorConfig{
		Launch: fleetplugin.LaunchConfig{
			Dir:          buildExamplePlugin(t),
			Name:         "example",
			Env:          append([]string{"GGSCALE_EXAMPLE_CALL_LOG=" + callLog}, env...),
			AllowedCIDRs: []string{"127.0.0.0/8"},
		},
		Logger: logger,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sup.Close() })
	return sup, callLog
}

func TestHost_should_not_send_a_connection_to_a_version_1_plugin(t *testing.T) {
	sup, callLog := exampleSupervisor(t, nil, "GGSCALE_EXAMPLE_PROTOCOL=1")

	_, defaultErr := sup.Allocate(context.Background(), nil, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})
	_, connErr := sup.Allocate(context.Background(), testConnection("https://203.0.113.10"), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	calls, raw := readCalls(t, callLog)
	assert.Equal(t, 1, sup.ProtocolVersion())
	assert.NoError(t, defaultErr)
	assert.ErrorIs(t, connErr, fleet.ErrPluginTooOld)
	assert.Equal(t, []callLine{{Call: "allocate"}}, calls, "only the call without a connection reached the plugin")
	assert.NotContains(t, raw, connectionMarker)
}

func TestHost_with_a_version_1_plugin_should_report_that_it_serves_no_connection(t *testing.T) {
	sup, _ := exampleSupervisor(t, nil, "GGSCALE_EXAMPLE_PROTOCOL=1")

	_, err := sup.ConnectionFields()

	assert.ErrorIs(t, err, fleet.ErrPluginTooOld)
}

func TestHost_should_send_the_connection_to_a_version_2_plugin(t *testing.T) {
	sup, callLog := exampleSupervisor(t, nil)

	_, err := sup.Allocate(context.Background(), testConnection("https://203.0.113.10"), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	require.NoError(t, err)
	calls, raw := readCalls(t, callLog)
	assert.Equal(t, 2, sup.ProtocolVersion())
	assert.Equal(t, []callLine{{Call: "allocate", ConnectionID: 9, ConnectionVersion: 3}}, calls)
	assert.NotContains(t, raw, connectionMarker, "the call log holds the secret")
}

// The token is a required secret of the example. A connection without it
// never reaches the plugin, which could serve it with other credentials.
func TestHost_should_not_send_a_connection_without_its_required_secret(t *testing.T) {
	sup, callLog := exampleSupervisor(t, nil)
	conn := testConnection("https://203.0.113.10")
	conn.Secrets = fleet.Secrets{}

	_, err := sup.Allocate(context.Background(), conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	calls, _ := readCalls(t, callLog)
	assert.ErrorIs(t, err, fleetplugin.ErrMissingSecret)
	assert.ErrorIs(t, err, fleet.ErrConnectionCredentials)
	assert.Empty(t, calls, "the connection reached the plugin")
}

func TestHost_should_read_the_field_list_of_the_plugin(t *testing.T) {
	sup, _ := exampleSupervisor(t, nil)

	got, err := sup.ConnectionFields()

	require.NoError(t, err)
	assert.Equal(t, []fleet.ConnectionField{
		{Key: "api_url", Label: "API URL", Help: "The https address of the backend.", Type: fleet.FieldURL, Required: true, LockedWhileActive: true},
		{Key: "token", Label: "Token", Help: "The token of the backend.", Type: fleet.FieldSecret, Required: true},
	}, got)
}

func TestHost_should_test_a_connection_in_the_plugin(t *testing.T) {
	sup, _ := exampleSupervisor(t, nil)

	got, err := sup.TestConnection(context.Background(), testConnection("https://203.0.113.10"))

	require.NoError(t, err)
	assert.Equal(t, fleet.TestResult{Reachable: true, CredentialsOK: true}, got)
}

func TestHost_ForgetConnection_should_reach_the_plugin(t *testing.T) {
	sup, callLog := exampleSupervisor(t, nil)

	err := sup.ForgetConnection(context.Background(), 9)

	require.NoError(t, err)
	calls, _ := readCalls(t, callLog)
	assert.Equal(t, []callLine{{Call: "forget", ConnectionID: 9}}, calls)
}

func TestHost_should_send_the_credentials_only_inside_the_request(t *testing.T) {
	sup, callLog := exampleSupervisor(t, nil)
	conn := testConnection("https://203.0.113.10")

	_, err := sup.TestConnection(context.Background(), conn)
	require.NoError(t, err)
	_, err = sup.Allocate(context.Background(), conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})
	require.NoError(t, err)

	calls, _ := readCalls(t, callLog)
	assert.Equal(t, []bool{false, false}, []bool{calls[0].SecretInEnv, calls[1].SecretInEnv})
}

func TestHost_connection_errors_of_the_plugin_should_reach_the_caller_as_fixed_texts(t *testing.T) {
	logs := &recordHandler{}
	sup, _ := exampleSupervisor(t, slog.New(logs))
	cases := map[string]error{
		"address_refused": fleet.ErrConnectionAddressRefused,
		"unreachable":     fleet.ErrConnectionUnreachable,
		"credentials":     fleet.ErrConnectionCredentials,
		"permissions":     fleet.ErrConnectionPermissions,
		"tls":             fleet.ErrConnectionTLS,
		"timeout":         fleet.ErrConnectionTimeout,
		"plugin":          fleet.ErrConnectionPlugin,
		"echo":            fleet.ErrConnectionPlugin,
	}
	for path, want := range cases {
		t.Run(path, func(t *testing.T) {
			err := sup.HealthCheck(context.Background(), testConnection("https://203.0.113.10/fail/"+path))

			assert.Equal(t, []any{true, want.Error()}, []any{errors.Is(err, want), errString(err)})
		})
	}
}

func TestHost_should_log_the_text_of_a_leaking_plugin_without_the_secret(t *testing.T) {
	logs := &recordHandler{}
	sup, _ := exampleSupervisor(t, slog.New(logs))

	_ = sup.HealthCheck(context.Background(), testConnection("https://203.0.113.10/fail/echo"))

	attrs := logs.find(slog.LevelWarn, "fleet plugin: connection call failed")
	require.NotNil(t, attrs)
	assert.Equal(t, "9", attrs["connection_id"])
	assert.Contains(t, attrs["plugin_text"], "refused the token")
	assert.NotContains(t, attrs["plugin_text"], connectionMarker, "the log holds the secret")
}

// The example in its drop mode acts as a plugin built from a proto without
// the connection field: it serves each call from its own default and names
// no connection in its answers. The host refuses each call kind.
func TestHost_should_refuse_each_answer_of_a_plugin_that_drops_the_connection(t *testing.T) {
	sup, callLog := exampleSupervisor(t, slog.New(slog.DiscardHandler), "GGSCALE_EXAMPLE_DROP_CONNECTION=1")
	ctx := context.Background()
	conn := testConnection("https://203.0.113.10")
	calls := map[string]func() error{
		"allocate": func() error {
			_, err := sup.Allocate(ctx, conn, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})
			return err
		},
		"deallocate": func() error { return sup.Deallocate(ctx, conn, 1, "ref") },
		"status": func() error {
			_, err := sup.Status(ctx, conn, 1, "ref")
			return err
		},
		"watch": func() error {
			ch, err := sup.Watch(ctx, conn, 1, "ref")
			if err != nil {
				return err
			}
			return (<-ch).Err
		},
		"health check": func() error { return sup.HealthCheck(ctx, conn) },
		"cleanup":      func() error { return sup.CleanupResolution(ctx, conn, 2, "mm_1", nil) },
		"list": func() error {
			_, err := sup.ListServers(ctx, conn)
			return err
		},
		"test connection": func() error {
			_, err := sup.TestConnection(ctx, conn)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()

			assert.ErrorIs(t, err, fleet.ErrConnectionPlugin)
		})
	}
	logged, raw := readCalls(t, callLog)
	for _, c := range logged {
		assert.Zero(t, c.ConnectionID, "the plugin served %s from its default", c.Call)
	}
	assert.NotContains(t, raw, connectionMarker)
}

func TestHost_should_refuse_a_start_of_a_plugin_that_drops_the_connection(t *testing.T) {
	sup, _ := exampleSupervisor(t, slog.New(slog.DiscardHandler), "GGSCALE_EXAMPLE_DROP_CONNECTION=1")

	_, err := sup.Allocate(context.Background(), testConnection("https://203.0.113.10"), fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	assert.ErrorIs(t, err, fleet.ErrConnectionNotUsed)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// oldHostClient starts the example plugin as a host of the release before
// protocol version 2 did: one plugin set of version 1, no list of versions.
func oldHostClient(t *testing.T) *goplugin.Client {
	t.Helper()
	cmd := exec.Command(filepath.Join(buildExamplePlugin(t), "ggscale-fleet-example")) // #nosec G204 -- test binary
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig:  fleetplugin.Handshake,
		Plugins:          fleetplugin.Set(nil, fleetplugin.ProtocolV1),
		Cmd:              cmd,
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		AutoMTLS:         true,
		Logger:           hclog.NewNullLogger(),
	})
	t.Cleanup(client.Kill)
	return client
}

func TestOldHost_should_use_a_version_2_plugin_at_version_1(t *testing.T) {
	client := oldHostClient(t)
	rpc, err := client.Client()
	require.NoError(t, err)
	raw, err := rpc.Dispense(fleetplugin.PluginName)
	require.NoError(t, err)
	backend, ok := raw.(fleet.Backend)
	require.True(t, ok)

	a, err := backend.Allocate(context.Background(), nil, fleet.AllocationRequest{TenantID: 1, ProjectID: 2})

	require.NoError(t, err)
	assert.Equal(t, []any{1, "127.0.0.1:7777"}, []any{client.NegotiatedVersion(), a.Address})
}
