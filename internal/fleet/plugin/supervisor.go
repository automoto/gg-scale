package plugin

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/automoto/gg-scale/internal/fleet"
)

// SupervisorConfig wires NewSupervisor. The interval/budget knobs exist
// primarily for tests; production uses the defaults.
type SupervisorConfig struct {
	Launch       LaunchConfig
	MaxRestarts  int           // default 3
	PollInterval time.Duration // default 1s
	// MaxBackoff caps the exponential backoff applied between restart
	// attempts. Default 30s.
	MaxBackoff time.Duration

	// PingInterval catches hung-but-alive plugins that Exited() can't see.
	PingInterval      time.Duration // default 10s
	PingFailureBudget int           // default 3
	// HealthResetThreshold is how many consecutive successful pings reset
	// the restart counter. A single healthy probe used to do it, which
	// let a flapping plugin restart forever; default 30 (~5 min at 10s
	// PingInterval).
	HealthResetThreshold int

	// Logger receives the records of plugin deaths. Default slog.Default().
	Logger *slog.Logger
}

// Supervisor wraps Plugin lifecycle: detects subprocess exit, restarts up to
// MaxRestarts consecutive deaths, and forwards fleet.Backend calls to
// whichever plugin is currently live. Implements fleet.Backend + io.Closer.
//
// restartCount is "consecutive failures since last healthy probe" — a
// successful Ping (in pingLoop or the immediate post-restart probe) resets
// it. Without that reset, a plugin that crashes once a year would
// eventually be abandoned.
type Supervisor struct {
	cfg SupervisorConfig

	mu      sync.RWMutex
	current *Plugin
	closed  bool // Close() was invoked; swap must refuse to adopt new plugins

	restartCount  atomic.Int64
	totalRestarts atomic.Int64
	done          chan struct{}
	doneOnce      sync.Once

	wg sync.WaitGroup // joined by Close()
}

// NewSupervisor launches the plugin once and starts the watcher + pingLoop
// goroutines. Returns an error if the initial Launch fails.
func NewSupervisor(cfg SupervisorConfig) (*Supervisor, error) {
	if cfg.MaxRestarts == 0 {
		cfg.MaxRestarts = 3
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = time.Second
	}
	if cfg.PingInterval == 0 {
		cfg.PingInterval = 10 * time.Second
	}
	if cfg.PingFailureBudget == 0 {
		cfg.PingFailureBudget = 3
	}
	if cfg.MaxBackoff == 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.HealthResetThreshold == 0 {
		cfg.HealthResetThreshold = 30
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Launch.Logger == nil {
		cfg.Launch.Logger = cfg.Logger
	}
	p, err := Launch(cfg.Launch)
	if err != nil {
		return nil, err
	}
	s := &Supervisor{cfg: cfg, current: p, done: make(chan struct{})}
	s.wg.Add(2)
	go s.watch()
	go s.pingLoop()
	return s, nil
}

func (s *Supervisor) shutdown() {
	s.doneOnce.Do(func() { close(s.done) })
}

func (s *Supervisor) watch() {
	defer s.wg.Done()
	t := time.NewTicker(s.cfg.PollInterval)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			s.mu.RLock()
			p := s.current
			s.mu.RUnlock()
			if p == nil || !p.client.Exited() {
				continue
			}
			s.handleExit(p)
		}
	}
}

// pingLoop probes the live plugin's gRPC Ping. After PingFailureBudget
// consecutive failures it force-kills the subprocess; the watch loop then
// observes the death and runs the normal restart path. The restartCount
// only resets after HealthResetThreshold consecutive healthy pings — a
// single OK probe used to wipe the budget, which let a flapping plugin
// crash-loop forever.
func (s *Supervisor) pingLoop() {
	defer s.wg.Done()
	t := time.NewTicker(s.cfg.PingInterval)
	defer t.Stop()
	consecutiveFail := 0
	consecutiveOK := 0
	var lastPinged *Plugin
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			s.mu.RLock()
			p := s.current
			s.mu.RUnlock()
			if p == nil {
				continue
			}
			// If the supervised plugin has swapped under us, the per-plugin
			// counters are stale — reset.
			if p != lastPinged {
				consecutiveFail = 0
				consecutiveOK = 0
				lastPinged = p
			}

			ctx, cancel := context.WithTimeout(context.Background(), s.cfg.PingInterval/2)
			err := p.Ping(ctx)
			cancel()

			if err == nil {
				consecutiveFail = 0
				consecutiveOK++
				if consecutiveOK >= s.cfg.HealthResetThreshold {
					s.restartCount.Store(0)
				}
				continue
			}
			consecutiveOK = 0
			consecutiveFail++
			if consecutiveFail < s.cfg.PingFailureBudget {
				continue
			}
			// Force the subprocess down — but only if it's still the
			// current plugin. A concurrent swap from handleExit could have
			// already replaced it; killing the new one would be incorrect.
			s.mu.RLock()
			stillCurrent := s.current == p
			s.mu.RUnlock()
			if stillCurrent {
				_ = p.Close()
			}
			consecutiveFail = 0
		}
	}
}

// handleExit restarts the plugin after dead stopped. It logs the last
// stderr lines of dead, so the operator can see why it stopped.
func (s *Supervisor) handleExit(dead *Plugin) {
	// During a shutdown the plugin can stop first (a signal to the whole
	// process group): that is no failure, and no new plugin must start.
	if s.stopping() {
		return
	}
	name := s.cfg.Launch.Name
	// swap closes dead. Kill waits for the reader of the process stderr
	// (start errors, panics); what went through the gRPC stdio stream after
	// Serve can still miss its last bytes.
	s.swap(nil)
	stderr := dead.stderr.Lines()
	s.cfg.Logger.Error("fleet plugin: plugin stopped", "plugin", name, "stderr", stderr)
	var lastErr error
	for {
		if n := int(s.restartCount.Load()); n >= s.cfg.MaxRestarts {
			s.cfg.Logger.Error("fleet plugin: stopped restarting the plugin",
				"plugin", name, "restarts", n, "stderr", stderr, "err", lastErr)
			s.shutdown() // permanent give-up; stop both goroutines
			return
		}
		// Exponential backoff between restart attempts caps fork-bomb risk on
		// a plugin that crashes immediately. Wait for the configured delay or
		// for the supervisor to be told to shut down.
		if backoff := s.restartBackoff(); backoff > 0 {
			select {
			case <-time.After(backoff):
			case <-s.done:
				return
			}
		}
		s.restartCount.Add(1)
		s.totalRestarts.Add(1)
		p, err := Launch(s.cfg.Launch)
		if err != nil {
			s.cfg.Logger.Warn("fleet plugin: restart launch failed", "plugin", name, "err", err, "restarts", s.restartCount.Load())
			lastErr = err
			continue
		}
		s.swap(p)
		return
	}
}

// stopping reports whether Close or a give-up has begun.
func (s *Supervisor) stopping() bool {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return true
	}
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// restartBackoff returns the exponential backoff between restart attempts:
// PollInterval * 2^restartCount, clamped to MaxBackoff. restartCount of 0
// means "first death", which doesn't pause.
func (s *Supervisor) restartBackoff() time.Duration {
	rc := s.restartCount.Load()
	if rc <= 0 {
		return 0
	}
	d := time.Duration(float64(s.cfg.PollInterval) * math.Pow(2, float64(rc)))
	if d > s.cfg.MaxBackoff {
		return s.cfg.MaxBackoff
	}
	return d
}

// swap replaces s.current with p and closes the previous plugin. If the
// supervisor is shutting down, the incoming p is closed instead of being
// adopted, so a Launch that completes after Close() does not leak the
// subprocess.
func (s *Supervisor) swap(p *Plugin) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if p != nil {
			_ = p.Close()
		}
		return
	}
	old := s.current
	s.current = p
	s.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// Pid returns the current plugin subprocess PID, or 0 if no plugin is live.
func (s *Supervisor) Pid() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		return 0
	}
	return s.current.Pid()
}

// Manifest returns the parsed manifest from the live plugin, or nil if no
// plugin is live or no sidecar was found.
func (s *Supervisor) Manifest() *Manifest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		return nil
	}
	return s.current.Manifest()
}

// RestartCount is the number of consecutive failed lifecycles since the
// last healthy Ping; reset on every successful probe.
func (s *Supervisor) RestartCount() int {
	return int(s.restartCount.Load())
}

// TotalRestartCount is the lifetime count of subprocess restarts. Never
// resets — useful for ops monitoring and tests that assert a restart
// happened without racing the consecutive-count reset.
func (s *Supervisor) TotalRestartCount() int {
	return int(s.totalRestarts.Load())
}

// Close stops the watcher + pingLoop and kills the current subprocess. Safe
// to call concurrently with an in-flight restart: swap() rejects the new
// plugin and closes it instead.
func (s *Supervisor) Close() error {
	s.mu.Lock()
	s.closed = true
	old := s.current
	s.current = nil
	s.mu.Unlock()

	s.shutdown()
	s.wg.Wait()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

var errNoPlugin = errors.New("fleet plugin: supervisor has no live plugin")

func (s *Supervisor) backend() (fleet.Backend, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		return nil, errNoPlugin
	}
	return s.current.Backend, nil
}

// Name returns plugin:<launch name>, the FLEET_BACKEND value and the backend
// string fleets are stored with. It does not depend on a live plugin.
func (s *Supervisor) Name() string {
	return "plugin:" + s.cfg.Launch.Name
}

// NotesPluginCalls marks the supervisor as a fleet.PluginCallNoter: the
// client of the live plugin notes each request, and errNoPlugin is no
// plugin call.
func (s *Supervisor) NotesPluginCalls() {}

// Allocate forwards to the live plugin.
func (s *Supervisor) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	b, err := s.backend()
	if err != nil {
		return nil, err
	}
	return b.Allocate(ctx, conn, req)
}

// Deallocate forwards to the live plugin.
func (s *Supervisor) Deallocate(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, ref string) error {
	b, err := s.backend()
	if err != nil {
		return err
	}
	return b.Deallocate(ctx, conn, id, ref)
}

// Status forwards to the live plugin.
func (s *Supervisor) Status(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, ref string) (fleet.Status, error) {
	b, err := s.backend()
	if err != nil {
		return fleet.StatusFailed, err
	}
	return b.Status(ctx, conn, id, ref)
}

// Watch forwards to the live plugin.
func (s *Supervisor) Watch(ctx context.Context, conn *fleet.Connection, id fleet.AllocationID, ref string) (<-chan fleet.StatusUpdate, error) {
	b, err := s.backend()
	if err != nil {
		return nil, err
	}
	return b.Watch(ctx, conn, id, ref)
}

// HealthCheck forwards to the live plugin.
func (s *Supervisor) HealthCheck(ctx context.Context, conn *fleet.Connection) error {
	b, err := s.backend()
	if err != nil {
		return err
	}
	return b.HealthCheck(ctx, conn)
}

// CleanupResolution forwards durable orphan recovery to capable plugins.
func (s *Supervisor) CleanupResolution(ctx context.Context, conn *fleet.Connection, projectID int64, id string, config map[string]string) error {
	backend, err := s.backend()
	if err != nil {
		return err
	}
	cleaner, ok := backend.(fleet.ResolutionCleaner)
	if !ok {
		return fleet.ErrUnsupported
	}
	return cleaner.CleanupResolution(ctx, conn, projectID, id, config)
}

// connectionCaller is the host side of the connection RPCs; *grpcClient
// implements it.
type connectionCaller interface {
	fleet.ConnectionBackend
	ConnectionFields() ([]fleet.ConnectionField, error)
}

func (s *Supervisor) connectionCaller() (connectionCaller, error) {
	b, err := s.backend()
	if err != nil {
		return nil, err
	}
	cc, ok := b.(connectionCaller)
	if !ok {
		return nil, fleet.ErrPluginTooOld
	}
	return cc, nil
}

// ProtocolVersion is the plugin protocol version of the live plugin, or 0 when
// no plugin is live. Each restart negotiates again.
func (s *Supervisor) ProtocolVersion() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current.ProtocolVersion()
}

// ConnectionFields returns the checked connection fields of the live plugin,
// or the reason why it cannot serve a project connection. The supervisor has
// the methods of fleet.ConnectionBackend in each case: check this error, not
// a type assertion, to know whether the plugin serves project connections.
func (s *Supervisor) ConnectionFields() ([]fleet.ConnectionField, error) {
	cc, err := s.connectionCaller()
	if err != nil {
		return nil, err
	}
	return cc.ConnectionFields()
}

// Fields returns the connection fields of the live plugin, or nil.
func (s *Supervisor) Fields() []fleet.ConnectionField {
	fields, err := s.ConnectionFields()
	if err != nil {
		return nil
	}
	return fields
}

// TestConnection forwards a connection test to the live plugin.
func (s *Supervisor) TestConnection(ctx context.Context, conn *fleet.Connection) (fleet.TestResult, error) {
	cc, err := s.connectionCaller()
	if err != nil {
		return fleet.TestResult{}, err
	}
	return cc.TestConnection(ctx, conn)
}

// ForgetConnection asks the live plugin to drop its cached client of a
// connection.
func (s *Supervisor) ForgetConnection(ctx context.Context, id int64) error {
	cc, err := s.connectionCaller()
	if err != nil {
		return err
	}
	return cc.ForgetConnection(ctx, id)
}

// ListServers forwards the search for lost servers to capable plugins.
func (s *Supervisor) ListServers(ctx context.Context, conn *fleet.Connection) ([]fleet.RunningServer, error) {
	backend, err := s.backend()
	if err != nil {
		return nil, err
	}
	lister, ok := backend.(fleet.ServerLister)
	if !ok {
		return nil, fleet.ErrUnsupported
	}
	return lister.ListServers(ctx, conn)
}
