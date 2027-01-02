package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
	"github.com/automoto/gg-scale/internal/webutil"
)

// validPluginName constrains FLEET_BACKEND=plugin:<name> so the launcher
// cannot resolve a path outside cfg.PluginDir. Operator-controlled input —
// defence-in-depth, not a request-boundary check.
var validPluginName = fleet.PluginNamePattern

// LaunchConfig resolves to the binary path "<Dir>/ggscale-fleet-<Name>".
type LaunchConfig struct {
	Dir  string   // default /etc/ggscale/plugins
	Name string   // suffix after ggscale-fleet-; matches FLEET_BACKEND=plugin:<name>
	Env  []string // extra env for the subprocess; a name that looks like a secret is dropped
	// SecretEnv is passed to the subprocess as it is. The host puts only the
	// values here that the plugin needs, for example its cluster token.
	SecretEnv []string
	// AllowedCIDRs is the address allow-list (FLEET_CONNECTION_ALLOWED_CIDRS)
	// that the host sends in each project connection. The credentials of a
	// connection travel only inside the request, never in Env or SecretEnv.
	AllowedCIDRs []string
	// AllowedPorts is FLEET_CONNECTION_ALLOWED_PORTS, sent in each project
	// connection.
	AllowedPorts []uint16
	// ManifestTimeout bounds the GetManifest call after the start. Default
	// 10s.
	ManifestTimeout time.Duration
	// Logger gets the plugin text of a failed connection call and a refused
	// field list. Default slog.Default().
	Logger *slog.Logger
}

// CommandEnv is the whole environment of the subprocess: the safe host
// variables, Env without the names that look like secrets, and SecretEnv.
// No other host variable (DB credentials, JWT keys, SMTP passwords, …)
// reaches the plugin.
func (c LaunchConfig) CommandEnv() []string {
	return append(webutil.ScrubEnv(c.Env), c.SecretEnv...)
}

// BinaryPath is the absolute path the host expects for the named plugin.
func (c LaunchConfig) BinaryPath() string {
	dir := c.Dir
	if dir == "" {
		dir = "/etc/ggscale/plugins"
	}
	return filepath.Join(dir, "ggscale-fleet-"+c.Name)
}

// Plugin is the host's handle on a running subprocess. It satisfies
// fleet.Backend (via the embedded gRPC client) and io.Closer (Kill on
// shutdown). The optional Manifest carries metadata from the sidecar TOML
// file if present at launch time.
type Plugin struct {
	fleet.Backend
	client   *goplugin.Client
	manifest *Manifest
	stderr   *stderrTail // last stderr bytes, to show why the plugin stopped
	version  int         // the negotiated protocol version
}

// ProtocolVersion is the plugin protocol version that this launch
// negotiated.
func (p *Plugin) ProtocolVersion() int {
	if p == nil {
		return 0
	}
	return p.version
}

// Manifest returns the parsed sidecar manifest, or nil if none was present.
func (p *Plugin) Manifest() *Manifest {
	if p == nil {
		return nil
	}
	return p.manifest
}

// Close is idempotent; hashicorp/go-plugin guards double-kill internally.
func (p *Plugin) Close() error {
	if p == nil || p.client == nil {
		return nil
	}
	p.client.Kill()
	return nil
}

// Pid is the running subprocess PID, or 0 if the plugin is not (yet) live.
func (p *Plugin) Pid() int {
	if p == nil || p.client == nil {
		return 0
	}
	if rc := p.client.ReattachConfig(); rc != nil {
		return rc.Pid
	}
	return 0
}

// pinger is the gRPC liveness probe; *grpcClient implements it. Kept private
// because it is not part of the fleet.Backend public contract.
type pinger interface {
	Ping(ctx context.Context) error
}

// Ping invokes the plugin's gRPC Ping RPC. Returns nil if the backend does
// not implement the probe (e.g. an in-tree backend wrapped for tests).
func (p *Plugin) Ping(ctx context.Context) error {
	if p == nil || p.Backend == nil {
		return errors.New("fleet plugin: ping on nil plugin")
	}
	if pp, ok := p.Backend.(pinger); ok {
		return pp.Ping(ctx)
	}
	return nil
}

// Launch starts the named plugin binary and returns a Backend wrapper around
// the resulting gRPC client. Caller owns the returned *Plugin and must Close
// it during shutdown.
func Launch(cfg LaunchConfig) (*Plugin, error) {
	if !validPluginName.MatchString(cfg.Name) {
		return nil, errors.New("fleet plugin: invalid plugin name (lowercase alphanumerics, _ and -, max 64 chars)")
	}
	binPath := cfg.BinaryPath()
	if err := verifyPluginPath(binPath); err != nil {
		return nil, err
	}
	manifest, err := readManifest(binPath)
	if err != nil {
		return nil, err
	}
	if err := verifyManifestSHA256(binPath, manifest); err != nil {
		return nil, err
	}
	// #nosec G204 -- bin is composed from cfg.Dir (operator config) and a
	// regex-validated plugin name; no untrusted input flows in.
	cmd := exec.Command(binPath)
	cmd.Env = cfg.CommandEnv()
	stderr := &stderrTail{}
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig: Handshake,
		// go-plugin picks the highest version that both sides offer, and
		// dispenses the plugin set of that version.
		VersionedPlugins: VersionedPlugins(nil),
		Cmd:              cmd,
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		AutoMTLS:         true,
		Logger:           hclog.NewNullLogger(),
		// Stderr is the stderr of the process (start errors, panics);
		// SyncStderr gets what the plugin writes to os.Stderr after Serve.
		Stderr:     stderr,
		SyncStderr: stderr,
	})
	rpc, err := client.Client()
	if err != nil {
		// Kill waits for the reader of the process stderr, so after it the
		// tail has all that the plugin wrote before Serve: its start errors.
		client.Kill()
		return nil, startFailure(cfg.Name, stderr.LastLine(), err)
	}
	raw, err := rpc.Dispense(PluginName)
	if err != nil {
		client.Kill()
		return nil, fmt.Errorf("fleet plugin %q: dispense: %w", cfg.Name, err)
	}
	backend, ok := raw.(*grpcClient)
	if !ok {
		client.Kill()
		return nil, fmt.Errorf("fleet plugin %q: unexpected impl type %T", cfg.Name, raw)
	}
	backend.allowedCIDRs = slices.Clone(cfg.AllowedCIDRs)
	backend.allowedPorts = slices.Clone(cfg.AllowedPorts)
	if cfg.Logger != nil {
		backend.logger = cfg.Logger
	}
	// The permission list is keyed by the name that the plugin answers, read
	// once here and cached, not by the launch name that the operator chose.
	backend.permissions = knownPermissions[loadName(cfg, backend)]
	warnManifestVersion(backend.logger, cfg.Name, manifest, backend.version)
	backend.fields, backend.fieldsErr = loadFields(cfg, backend)
	return &Plugin{Backend: backend, client: client, manifest: manifest, stderr: stderr, version: backend.version}, nil
}

// loadName asks the plugin for its name with the manifest timeout and caches
// it in c. A plugin that does not answer has no name ("") and so no known
// permission: each name that its test reports is unknown.
func loadName(cfg LaunchConfig, c *grpcClient) string {
	timeout := cfg.ManifestTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := c.client.Name(ctx, &fleetpb.NameRequest{})
	if err != nil {
		c.logger.Warn("fleet plugin: the plugin did not answer its name", "plugin", cfg.Name)
		return ""
	}
	c.nameMu.Lock()
	defer c.nameMu.Unlock()
	c.cachedName = resp.GetName()
	return c.cachedName
}

// loadFields asks a version 2 plugin for its connection fields. A refused or
// missing list does not stop the start: the plugin still serves the platform
// default, and the client refuses each call with a connection.
func loadFields(cfg LaunchConfig, c *grpcClient) ([]fleet.ConnectionField, error) {
	if c.version < ProtocolV2 {
		return nil, fleet.ErrPluginTooOld
	}
	timeout := cfg.ManifestTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	fields, err := c.fetchFields(ctx)
	if err == nil || errors.Is(err, ErrNoConnectionFields) {
		return fields, err
	}
	// The cause can hold text that the plugin chose: only a short form goes
	// to the log, and no caller sees it.
	c.logger.Warn("fleet plugin: the plugin cannot serve a project connection", "plugin", cfg.Name, "cause", scrubText(err.Error(), nil))
	return nil, fmt.Errorf("fleet plugin %q: the connection field list is refused: %w", cfg.Name, ErrCannotServeConnections)
}

var _ io.Closer = (*Plugin)(nil)

// startError is a plugin that stopped at start with a cause line on its
// stderr. It prints only the cause: the go-plugin text ("not compiled for this
// architecture") would point the operator the wrong way. Unwrap gives it.
type startError struct {
	name, cause string
	err         error
}

func (e *startError) Error() string {
	return fmt.Sprintf("fleet plugin %q stopped at start: %s", e.name, e.cause)
}

func (e *startError) Unwrap() error { return e.err }

// startFailure returns the start error, with the cause line when there is one.
func startFailure(name, cause string, err error) error {
	if cause == "" {
		return fmt.Errorf("fleet plugin %q: connect: %w", name, err)
	}
	return &startError{name: name, cause: cause, err: err}
}

func verifyPluginPath(binPath string) error {
	dir := filepath.Dir(binPath)
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("fleet plugin: stat plugin dir: %w", err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("fleet plugin: plugin dir must not be a symlink: %s", dir)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("fleet plugin: plugin dir is not a directory: %s", dir)
	}
	if dirInfo.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("fleet plugin: plugin dir is group/world writable: %s", dir)
	}

	binInfo, err := os.Lstat(binPath)
	if err != nil {
		return fmt.Errorf("fleet plugin: stat binary: %w", err)
	}
	if binInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("fleet plugin: binary must not be a symlink: %s", binPath)
	}
	if !binInfo.Mode().IsRegular() {
		return fmt.Errorf("fleet plugin: binary is not a regular file: %s", binPath)
	}
	if binInfo.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("fleet plugin: binary is not executable: %s", binPath)
	}
	if binInfo.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("fleet plugin: binary is group/world writable: %s", binPath)
	}
	return nil
}

// verifyManifestSHA256 enforces the manifest's optional binary hash. A
// missing sha256 field logs a warning (warn-only mode) and proceeds; a
// declared-but-mismatching hash refuses the launch entirely.
func verifyManifestSHA256(binPath string, m *Manifest) error {
	if m == nil || m.SHA256 == "" {
		slog.Warn("fleet plugin: launching without manifest sha256 verification",
			"binary", binPath,
			"hint", "add `sha256 = \"<hex>\"` to the .manifest.toml to enable integrity checks")
		return nil
	}
	f, err := os.Open(binPath) // #nosec G304 -- operator-controlled path
	if err != nil {
		return fmt.Errorf("fleet plugin: open binary for sha256: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("fleet plugin: hash binary: %w", err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != m.SHA256 {
		return fmt.Errorf("fleet plugin: binary sha256 mismatch (manifest=%s actual=%s)", m.SHA256, actual)
	}
	return nil
}
