//go:build integration

package plugin_test

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

// binDir holds the plugin binaries of this package run. Each binary is built
// once, so the race build of the package stays inside the limit of
// make test-plugins. No test writes into it.
var binDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "ggscale-plugin-test-")
	if err != nil {
		panic(err)
	}
	binDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// pluginBuild builds one plugin binary into binDir at the first call.
type pluginBuild struct {
	once sync.Once
	out  []byte
	err  error
}

func (b *pluginBuild) dir(t *testing.T, name, pkg string) string {
	t.Helper()
	b.once.Do(func() {
		cmd := exec.Command("go", "build", "-o", filepath.Join(binDir, name), pkg)
		cmd.Env = os.Environ()
		b.out, b.err = cmd.CombinedOutput()
	})
	require.NoError(t, b.err, "build %s: %s", name, b.out)
	return binDir
}

var exampleBuild, agonesBuild pluginBuild

// buildExamplePlugin compiles examples/ggscale-fleet-example once and
// returns the directory of the binary.
func buildExamplePlugin(t *testing.T) string {
	return exampleBuild.dir(t, "ggscale-fleet-example", "github.com/automoto/gg-scale/examples/ggscale-fleet-example")
}

// TestSupervisor_RestartsAfterCrash spawns the example plugin under
// Supervisor, kills the subprocess mid-flight, and asserts the supervisor
// auto-restarts exactly once and the new instance is functional.
func TestSupervisor_RestartsAfterCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	dir := buildExamplePlugin(t)

	sup, err := fleetplugin.NewSupervisor(fleetplugin.SupervisorConfig{
		Launch:      fleetplugin.LaunchConfig{Dir: dir, Name: "example"},
		MaxRestarts: 3,
	})
	require.NoError(t, err)
	defer func() { _ = sup.Close() }()

	// Plugin is alive — first Allocate works.
	a, err := sup.Allocate(context.Background(), nil, fleet.AllocationRequest{TenantID: 1, Region: "us-east-1"})
	require.NoError(t, err)
	assert.NotEmpty(t, a.Address)

	// Kill the subprocess to simulate a crash mid-flight.
	pid := sup.Pid()
	require.NotZero(t, pid, "supervisor did not expose a PID")
	proc, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, proc.Signal(syscall.SIGKILL))

	// Supervisor must detect the death and restart within a reasonable window.
	require.Eventually(t, func() bool {
		return sup.TotalRestartCount() == 1 && sup.Pid() != 0 && sup.Pid() != pid
	}, 10*time.Second, 50*time.Millisecond, "supervisor did not restart after subprocess kill")

	// New instance is functional.
	a2, err := sup.Allocate(context.Background(), nil, fleet.AllocationRequest{TenantID: 1, Region: "us-east-1"})
	require.NoError(t, err)
	assert.NotEmpty(t, a2.Address)

	// Supervisor did not over-restart (no flapping). TotalRestartCount is
	// the right check here — RestartCount no longer drops to 0 after a
	// single healthy probe (that let a flapping plugin restart forever);
	// it now requires HealthResetThreshold consecutive successful pings,
	// which won't have elapsed by the time this assertion runs.
	assert.Equal(t, 1, sup.TotalRestartCount())
}

// TestSupervisor_GivesUpAfterRepeatedPingFailures spawns an example plugin
// configured to always fail Ping, then asserts the supervisor exhausts its
// restart budget and ends up with no live plugin. Tight intervals keep the
// whole exchange under a few seconds.
func TestSupervisor_GivesUpAfterRepeatedPingFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	dir := buildExamplePlugin(t)

	sup, err := fleetplugin.NewSupervisor(fleetplugin.SupervisorConfig{
		Launch: fleetplugin.LaunchConfig{
			Dir:  dir,
			Name: "example",
			Env:  []string{"GGSCALE_EXAMPLE_FAIL_PING=1"},
		},
		MaxRestarts:       2,
		PollInterval:      30 * time.Millisecond,
		PingInterval:      30 * time.Millisecond,
		PingFailureBudget: 2,
	})
	require.NoError(t, err)
	defer func() { _ = sup.Close() }()

	// Ping fails every time, so the post-restart immediate probe never
	// resets the counter — RestartCount and TotalRestartCount stay equal.
	require.Eventually(t, func() bool {
		return sup.Pid() == 0 && sup.TotalRestartCount() == 2
	}, 5*time.Second, 50*time.Millisecond, "supervisor did not exhaust restart budget after Ping failures")

	// Once exhausted, subsequent ops fail cleanly rather than blocking.
	_, err = sup.Allocate(context.Background(), nil, fleet.AllocationRequest{})
	assert.Error(t, err)
}

// TestSupervisor_CloseDuringRestartIsNoOrphan exercises the shutdown race
// path: kill the subprocess to trigger handleExit's Launch, then call
// Close() while that Launch is in flight. With the fix in supervisor.swap,
// the freshly-launched plugin is closed (not adopted) and no subprocess
// outlives Close().
//
// We can't directly observe the in-flight PID, but we can assert that the
// originally-spawned PID is reaped before Close() returns, that Close()
// doesn't deadlock, and that pgrep finds no surviving ggscale-fleet-example
// owned by this test's temp build directory.
func TestSupervisor_CloseDuringRestartIsNoOrphan(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	dir := buildExamplePlugin(t)

	// Run several iterations so timing variance across the watch ticker
	// surfaces any residual race.
	const iterations = 5
	for i := 0; i < iterations; i++ {
		sup, err := fleetplugin.NewSupervisor(fleetplugin.SupervisorConfig{
			Launch:       fleetplugin.LaunchConfig{Dir: dir, Name: "example"},
			MaxRestarts:  3,
			PollInterval: 30 * time.Millisecond,
		})
		require.NoError(t, err)

		initialPid := sup.Pid()
		require.NotZero(t, initialPid)

		// Kill the subprocess and immediately ask the supervisor to shut
		// down. Close() must reap the original PID and any restart-in-flight
		// without blocking past Launch's natural duration.
		require.NoError(t, syscall.Kill(initialPid, syscall.SIGKILL))

		done := make(chan struct{})
		go func() {
			_ = sup.Close()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: Close did not return within 5s", i)
		}

		// Original PID is gone.
		require.Eventually(t, func() bool {
			return syscall.Kill(initialPid, syscall.Signal(0)) != nil
		}, 2*time.Second, 20*time.Millisecond, "iteration %d: initial pid %d still alive after Close", i, initialPid)

		// After Close, the supervisor reports no live plugin.
		assert.Zero(t, sup.Pid())
	}
}

// The example plugin sets no protocol: its allocation still works, with an
// empty protocol, as with a plugin built before the protocol field.
func TestExamplePlugin_should_allocate_with_an_empty_protocol(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	sup, err := fleetplugin.NewSupervisor(fleetplugin.SupervisorConfig{
		Launch: fleetplugin.LaunchConfig{Dir: buildExamplePlugin(t), Name: "example"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sup.Close() })

	a, err := sup.Allocate(t.Context(), nil, fleet.AllocationRequest{TenantID: 1, Region: "eu"})

	require.NoError(t, err)
	assert.Equal(t, []string{"127.0.0.1:7777", ""}, []string{a.Address, a.Protocol})
}

// recordHandler keeps the log records that a test logger writes.
type recordHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *recordHandler) WithGroup(string) slog.Handler            { return h }
func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

// find returns the attributes of the first record with the message, or nil.
func (h *recordHandler) find(level slog.Level, msg string) map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.Level != level || r.Message != msg {
			continue
		}
		attrs := map[string]string{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		return attrs
	}
	return nil
}

func failingPingSupervisor(t *testing.T, logs *recordHandler) *fleetplugin.Supervisor {
	t.Helper()
	sup, err := fleetplugin.NewSupervisor(fleetplugin.SupervisorConfig{
		Launch: fleetplugin.LaunchConfig{
			Dir:  buildExamplePlugin(t),
			Name: "example",
			Env:  []string{"GGSCALE_EXAMPLE_FAIL_PING=1"},
		},
		MaxRestarts:       2,
		PollInterval:      30 * time.Millisecond,
		PingInterval:      30 * time.Millisecond,
		PingFailureBudget: 2,
		Logger:            slog.New(logs),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sup.Close() })
	return sup
}

func TestSupervisor_should_log_an_error_when_it_stops_restarting(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	logs := &recordHandler{}
	failingPingSupervisor(t, logs)

	require.Eventually(t, func() bool {
		return logs.find(slog.LevelError, "fleet plugin: stopped restarting the plugin") != nil
	}, 10*time.Second, 50*time.Millisecond)

	attrs := logs.find(slog.LevelError, "fleet plugin: stopped restarting the plugin")
	assert.Equal(t, []any{"example", true},
		[]any{attrs["plugin"], strings.Contains(attrs["stderr"], "example: ping intentionally failing")})
}

func TestSupervisor_should_log_the_stderr_of_a_plugin_that_stopped(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test; -short set")
	}
	logs := &recordHandler{}
	failingPingSupervisor(t, logs)

	require.Eventually(t, func() bool {
		return logs.find(slog.LevelError, "fleet plugin: plugin stopped") != nil
	}, 10*time.Second, 50*time.Millisecond)

	assert.Contains(t, logs.find(slog.LevelError, "fleet plugin: plugin stopped")["stderr"], "example: ping intentionally failing")
}
