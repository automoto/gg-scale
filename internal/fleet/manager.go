package fleet

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/automoto/gg-scale/internal/db"
)

// Store is the persistence dependency the Manager owns. Implementations live
// in store.go (Postgres-backed) and in tests (in-memory). The shape is
// minimal on purpose: the manager doesn't expose query helpers, so the only
// surface to maintain is the lifecycle four-pack plus Get plus a couple of
// control panel read paths.
type Store interface {
	// InsertPending inserts the pending row of a start. With ref it reads the
	// connection again under the project lock and returns that row: the start
	// uses only it.
	InsertPending(ctx context.Context, req AllocationRequest, backend string, ref *ConnectionRef) (AllocationID, *Connection, error)
	MarkReady(ctx context.Context, id AllocationID, backendRef, address string) error
	// MarkFailed ends the row. backendRef names a server that can still run;
	// an empty one keeps the stored ref. With mayRun the row stays live, so
	// that it counts for the limit and the cleanup job stops the server; a
	// row that was ended with no reference while the start ran comes back
	// live. With mayRun, a row that no write changed is ErrRowNotLive.
	MarkFailed(ctx context.Context, id AllocationID, backendRef string, mayRun bool) error
	// MarkNotUsed keeps the row failed and live with backendRef, and marks
	// it with ConnectionNotUsedLabel: the plugin did not run the start on
	// the connection, so no stop of this server reaches its server.
	MarkNotUsed(ctx context.Context, id AllocationID, backendRef string) error
	// MarkReady and Release must run the commit hook of ctx (see
	// WithCommitHook) in the transaction of the row change. Release changes
	// only a row that is not released, reports whether it did, and runs the
	// hook only then.
	Release(ctx context.Context, id AllocationID) (bool, error)
	// ReleasePendingWithoutRef releases the row only while it is pending
	// with no backend ref, and reports whether it did. It runs the commit
	// hook like Release.
	ReleasePendingWithoutRef(ctx context.Context, id AllocationID) (bool, error)
	// DeletePendingWithoutRef deletes the row of a start that made no server,
	// only while it is pending with no backend ref. It runs no commit hook.
	DeletePendingWithoutRef(ctx context.Context, id AllocationID) error
	Get(ctx context.Context, id AllocationID) (*Allocation, error)

	// List returns the most recent allocations for a project. include=true
	// includes terminal rows (shutdown/failed). offset is 0-based.
	List(ctx context.Context, projectID int64, includeTerminal bool, limit, offset int) ([]*Allocation, int64, error)

	// AppendEvent persists one entry on the per-allocation ring buffer.
	AppendEvent(ctx context.Context, id AllocationID, status Status, address, errMessage string) error

	// ListEvents returns the most recent ring-buffer entries for an allocation.
	ListEvents(ctx context.Context, id AllocationID, limit int) ([]Event, error)

	// BackendsForTenant lists distinct backends seen in this tenant's
	// allocations, with the row count for each.
	BackendsForTenant(ctx context.Context) ([]BackendStats, error)
}

// Event is one ring-buffer entry on fleet_allocation_events.
type Event struct {
	ID           int64
	AllocationID AllocationID
	Status       Status
	Address      string
	ErrMessage   string
	CreatedAt    time.Time
}

// BackendStats is one row of Store.BackendsForTenant.
type BackendStats struct {
	Name            string
	AllocationCount int64
}

// ManagerOptions controls retry and backoff behaviour. Tests pass Clock to
// suppress sleep; production leaves it nil and gets exponential backoff.
type ManagerOptions struct {
	// Retries is the number of additional Allocate attempts after the first
	// fails. Zero means a single attempt with no retries.
	Retries int
	// Clock returns the backoff duration before retry attempt n (1-indexed).
	// nil falls back to 100ms * 2^(n-1).
	Clock func(attempt int) time.Duration
	// MaxCapacity is the largest capacity that AllocateServer accepts. Zero
	// means no limit.
	MaxCapacity int
	// MaxLiveAllocations is the largest number of live allocations that a
	// project may have when a new one starts, by hand or for a match. Zero
	// means no limit.
	MaxLiveAllocations int

	// ProjectBackends are the plugins of FLEET_PROJECT_PLUGINS, by backend
	// name ("plugin:<name>"). Only they serve a fleet on a project
	// connection. A plugin that is also the platform default is the same
	// Backend. Empty: no fleet on a connection can start.
	ProjectBackends map[string]Backend
	// Connections reads and opens the connections. With none, no fleet on a
	// connection can start or stop.
	Connections ConnectionSource
	// Grants is the cached first grant read of a start: the backend grant of
	// each fleet, and fleet_connections for a fleet on a connection. With
	// none, a platform default fleet starts with no grant check (tests), and
	// a fleet on a connection is refused.
	Grants GrantReader
	// ConnectionCallTimeout limits each plugin call on a connection
	// (FLEET_CONNECTION_CALL_TIMEOUT). Zero means no limit.
	ConnectionCallTimeout time.Duration
	// MaxConnectionCallsInFlight is the largest number of calls on one
	// connection at the same time on this host
	// (FLEET_CONNECTION_MAX_CALLS_IN_FLIGHT). Zero means no limit.
	MaxConnectionCallsInFlight int
	// ConnectionAdmin is the connection writes that ConnectionAdmin returns
	// to the control panel and the management API. nil: none.
	ConnectionAdmin *ConnectionAdmin
	// StartTimeout limits the backend calls of one start, its tries
	// included (FLEET_START_TIMEOUT). Zero means defaultStartTimeout. The
	// stale start age is this timeout and staleStartMargin.
	StartTimeout time.Duration
}

// Manager is the matchmaker-facing entry point to the fleet subsystem. It
// resolves a target for each call: the platform default backend (no
// connection) or a project plugin with the connection of the fleet (a start)
// or of the allocation row (a stop). The fleet store is consulted on every
// Allocate so per-template config (image, agones fleet name, plugin opaque
// config) can change without restarting the manager.
type Manager struct {
	store   Store
	fleets  FleetStore
	backend Backend
	opts    ManagerOptions
	limiter *connLimiter
	// watches limits the open watch streams of each connection apart from
	// the calls, so an open stream never holds a stop.
	watches *connLimiter
}

// NewManager wires a Manager around the provided allocation store, fleet
// template store, and platform default backend (nil when FLEET_BACKEND is
// empty). The backend's Name() is matched against each platform default
// fleet's stored backend on Allocate; mismatches fail closed so an operator
// running ggscale with FLEET_BACKEND=plugin:agones can't accidentally route
// allocations through the template of another plugin. The project plugins
// and the connection store are in opts.
func NewManager(store Store, fleets FleetStore, backend Backend, opts ManagerOptions) *Manager {
	cfg := opts
	if cfg.Clock == nil {
		cfg.Clock = defaultBackoff
	}
	m := &Manager{
		store: store, fleets: fleets, backend: backend, opts: cfg,
		limiter: newConnLimiter(cfg.MaxConnectionCallsInFlight),
		watches: newConnLimiter(cfg.MaxConnectionCallsInFlight),
	}
	// The test, probe and forget calls of the connection admin count in the
	// same limit of each connection as the calls of the manager.
	if cfg.ConnectionAdmin != nil {
		cfg.ConnectionAdmin.limiter = m.limiter
	}
	return m
}

// ErrFleetRequired is returned by Allocate when the request omits FleetID.
var ErrFleetRequired = errors.New("fleet: AllocationRequest.FleetID is required")

// ErrFleetBackendMismatch is returned by Allocate when the fleet's backend
// field doesn't match the configured manager backend.
var ErrFleetBackendMismatch = errors.New("fleet: fleet backend does not match the configured backend")

// ErrStartedByOtherBackend is returned by Deallocate for a server that another
// backend started. This one cannot stop it, so the row stays.
var ErrStartedByOtherBackend = errors.New("fleet: another fleet backend started this server")

// ErrStartInProgress refuses the stop of a pending row with no reference
// while its start can still run: a release now would leave the server that
// the start makes with no live row. The caller tries again later.
var ErrStartInProgress = errors.New("fleet: the start of this server is still in progress; try again")

// ErrNotPending is the answer of MarkReady for a row that is no longer
// pending: it was ended while its start ran.
var ErrNotPending = errors.New("fleet: the allocation is no longer pending")

// ErrRowNotLive is the answer of a write that had to keep the row of a
// server that can still run live, and changed no row.
var ErrRowNotLive = errors.New("fleet: the row of a server that can still run is not live")

// defaultStartTimeout limits the backend calls of one start. The cleanup
// steps after it have their own limits (allocationCleanupTimeout and
// tryCleanupTimeout), so a start with its cleanup ends in about 7 minutes.
const defaultStartTimeout = 5 * time.Minute

// staleStartMargin is added to the start timeout to get the stale start age:
// the age, on the host clock, of a pending row after which no live host
// still runs its start. It is longer than the cleanup steps after a start.
const staleStartMargin = 5 * time.Minute

// staleClockMargin is added to the stale start age in the cleanup job
// queries, which use the database clock: a row that the job reads as stale
// is past the stale start age also with a few minutes of clock difference
// between a host and the database.
const staleClockMargin = 5 * time.Minute

func (m *Manager) startTimeout() time.Duration {
	if m.opts.StartTimeout > 0 {
		return m.opts.StartTimeout
	}
	return defaultStartTimeout
}

func (m *Manager) staleStartAge() time.Duration {
	return m.startTimeout() + staleStartMargin
}

// StaleRowAge is the age, on the database clock, of a pending row that the
// cleanup job takes as a start that ended.
func (m *Manager) StaleRowAge() time.Duration {
	return m.staleStartAge() + staleClockMargin
}

const (
	allocationCleanupTimeout = 30 * time.Second
	// tryCleanupTimeout is shorter, because the caller waits for it.
	tryCleanupTimeout = 10 * time.Second
	// manualResolution starts the ResolutionLabel of a server that no match
	// asked for.
	manualResolution = "manual-"
)

// Allocate persists a pending row, asks the backend to bring up a server,
// and persists the result. On terminal failure the row is marked failed and
// a non-nil error is returned so the matchmaker can re-queue the ticket.
func (m *Manager) Allocate(ctx context.Context, req AllocationRequest) (*Allocation, error) {
	if req.FleetID == 0 {
		return nil, ErrFleetRequired
	}
	f, err := m.fleets.GetByID(ctx, req.FleetID)
	if err != nil {
		return nil, fmt.Errorf("fleet: resolve fleet %d: %w", req.FleetID, err)
	}
	// A fleet of another project never serves the request. The Agones plugin
	// backend labels the allocation with req.ProjectID, so it must be the
	// project of the fleet row.
	if f.DeletedAt != nil || f.ProjectID != req.ProjectID {
		return nil, fmt.Errorf("fleet: resolve fleet %d: %w", req.FleetID, ErrFleetNotFound)
	}
	t, ref, err := m.startTarget(ctx, req, f)
	if err != nil {
		return nil, fmt.Errorf("fleet: allocate on fleet %d: %w", req.FleetID, err)
	}
	req.Backend = f.Backend
	if req.Config, err = f.OpenedConfig(ctx); err != nil {
		return nil, fmt.Errorf("fleet: resolve fleet %d: %w", req.FleetID, err)
	}

	req.MaxLive = m.opts.MaxLiveAllocations
	if req.Labels[ResolutionLabel] == "" {
		labels := map[string]string{ResolutionLabel: manualResolution + rand.Text()}
		maps.Copy(labels, req.Labels)
		req.Labels = labels
	}
	// A start on a busy connection fails at once, as on a full fleet, so one
	// slow cluster does not hold the callers of others. The slot is held for
	// the whole start, its tries and its cleanup.
	if ref != nil {
		release, ok := m.limiter.tryAcquire(ref.ID)
		if !ok {
			return nil, fmt.Errorf("fleet: allocate on fleet %d: %w", req.FleetID, ErrConnectionBusy)
		}
		defer release()
	}

	id, conn, err := m.store.InsertPending(ctx, req, t.name, ref)
	if err != nil {
		return nil, err // the store names the insert
	}
	// The insert checked the caller. A server can start now, so the writes that
	// follow must work also when the session of the caller ends.
	ctx = db.WithoutTxCheck(ctx)
	// The platform default has no call timeout: this limit keeps each start
	// younger than the stale start age, after which a stop may release its
	// row.
	ctx, cancelStart := context.WithTimeout(ctx, m.startTimeout())
	defer cancelStart()
	if ref != nil {
		// From here on the start uses only the row that the insert read again
		// under the project lock, never the row of the first read. A delete or
		// a change of a locked field (DeleteConnection, UpdateConnection)
		// takes the same lock and refuses while this row is unreleased, so
		// the locked fields stay what the plugin gets.
		if err := m.openForStart(conn, req.TenantID, f); err != nil {
			return nil, errors.Join(fmt.Errorf("fleet: allocate on fleet %d: %w", req.FleetID, err), m.deleteWithoutServer(ctx, id))
		}
		t.conn = conn
	}
	m.appendEvent(ctx, id, StatusPending, "", "")

	var lastErr error
	var leftRef string
	mayRun := false
	for attempt := 0; attempt <= m.opts.Retries; attempt++ {
		if attempt > 0 {
			if d := m.opts.Clock(attempt); d > 0 {
				select {
				case <-ctx.Done():
					_ = m.markFailed(ctx, t, id, "", false, ctx.Err())
					return nil, ctx.Err()
				case <-time.After(d):
				}
			}
		}
		alloc, err := m.backendAllocate(ctx, t, id, req)
		if err == nil {
			if err := m.store.MarkReady(ctx, id, alloc.BackendRef, alloc.Address); err != nil {
				m.cleanupAfterMarkReadyFailure(ctx, t, id, alloc, err)
				return nil, fmt.Errorf("fleet: mark ready: %w", err)
			}
			alloc.ID = id
			alloc.TenantID = req.TenantID
			alloc.ProjectID = req.ProjectID
			alloc.FleetID = req.FleetID
			alloc.Backend = t.name
			alloc.Region = req.Region
			alloc.Status = StatusReady
			alloc.ConnectionID = nil
			if t.conn != nil {
				alloc.ConnectionID = &t.conn.ID
			}
			m.appendEvent(ctx, id, StatusReady, alloc.Address, "")
			return alloc, nil
		}
		// The plugin did not use the connection, so the server can run on
		// another cluster. No more try, no cleanup call and no stop on the
		// platform default: the row stays failed with the reference for an
		// operator.
		if errors.Is(err, ErrConnectionNotUsed) {
			return nil, m.endNotUsed(ctx, t, id, alloc, err)
		}
		// No more try. The answer is not stored. With a reference whose stop
		// failed, the row keeps it and stays live; else the label cleanup
		// runs, and a failed one keeps the row live, as after a failed try.
		if errors.Is(err, errBadAnswer) {
			lastErr, leftRef, mayRun = err, "", false
			if alloc != nil {
				leftRef, mayRun = alloc.BackendRef, true
			} else if cleanupErr := m.cleanupTry(ctx, t, req); cleanupErr != nil {
				lastErr = errors.Join(err, cleanupErr)
				mayRun = !errors.Is(cleanupErr, ErrUnsupported)
			}
			break
		}
		// After an earlier try, the row stays: a lost start can still make a
		// server, and the cleanup job stops only servers that have a row.
		if attempt == 0 && errors.Is(err, ErrCapacity) {
			return nil, errors.Join(t.safe(err), m.deleteWithoutServer(ctx, id))
		}
		lastErr = err
		if alloc != nil {
			leftRef = alloc.BackendRef
		}
		// The try can have started a server and lost the answer. Without a
		// cleanup, one more try could leave one more server.
		if cleanupErr := m.cleanupTry(ctx, t, req); cleanupErr != nil {
			lastErr = errors.Join(err, cleanupErr)
			// Without a label search, the job could not end the row.
			mayRun = leftRef != "" || !errors.Is(cleanupErr, ErrUnsupported)
			break
		}
		leftRef = ""
	}

	if err := m.markFailed(ctx, t, id, leftRef, mayRun, lastErr); err != nil {
		return nil, errors.Join(t.safe(lastErr), fmt.Errorf("fleet: mark failed: %w", err))
	}
	return nil, fmt.Errorf("fleet: allocate: %w", t.safe(lastErr))
}

// endNotUsed marks the row of a start that the plugin did not run on the
// connection: failed, may run, with the reference that the plugin gave.
func (m *Manager) endNotUsed(ctx context.Context, t target, id AllocationID, alloc *Allocation, cause error) error {
	ref, connID := "", int64(0)
	if alloc != nil && checkBackendRef(alloc.BackendRef) == nil {
		ref = alloc.BackendRef
	}
	if t.conn != nil {
		connID = t.conn.ID
	}
	slog.Error("fleet: the plugin did not use the connection of a start; a server can run on another cluster",
		"allocation_id", int64(id), "connection_id", connID, "backend_ref", ref)
	err := fmt.Errorf("fleet: allocate: %w", t.safe(cause))
	// The row must still be marked after the caller is gone.
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer cancel()
	if markErr := m.store.MarkNotUsed(markCtx, id, ref); markErr != nil {
		logNotLive(id, t, markErr)
		return errors.Join(err, fmt.Errorf("fleet: mark failed: %w", markErr))
	}
	m.appendEvent(markCtx, id, StatusFailed, "", t.text(cause))
	return err
}

// openForStart checks the row of the second read again and opens its
// credentials. Any error ends the start: there is no fallback.
func (m *Manager) openForStart(conn *Connection, tenantID int64, f *Fleet) error {
	if err := checkConnection(conn, tenantID, f); err != nil {
		return err
	}
	return m.opts.Connections.Open(conn)
}

// cleanupTry stops each server that carries the label of req. It also runs when
// the caller has left.
func (m *Manager) cleanupTry(ctx context.Context, t target, req AllocationRequest) error {
	cleaner, ok := t.backend.(ResolutionCleaner)
	if !ok {
		return ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tryCleanupTimeout)
	defer cancel()
	err := m.timed(ctx, t, func(ctx context.Context) error {
		return cleaner.CleanupResolution(ctx, t.conn, req.ProjectID, req.Labels[ResolutionLabel], req.Config)
	})
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("fleet: clean up after a failed start: %w", err)
	}
	return nil
}

// backendAllocate starts a server and refuses an answer that players cannot
// use. It stops the server of such an answer. If the stop fails too, it returns
// the server with the error.
func (m *Manager) backendAllocate(ctx context.Context, t target, id AllocationID, req AllocationRequest) (*Allocation, error) {
	var alloc *Allocation
	err := m.timed(ctx, t, func(ctx context.Context) error {
		var err error
		alloc, err = t.backend.Allocate(ctx, t.conn, req)
		return err
	})
	if errors.Is(err, ErrConnectionNotUsed) {
		return alloc, err // the reference of a server on an unknown cluster
	}
	if err != nil {
		return nil, err
	}
	if alloc == nil {
		return nil, errors.New("fleet: the backend returned no allocation")
	}
	if err := checkAnswer(alloc); err != nil {
		return m.endBadAnswer(ctx, t, id, alloc.BackendRef, err)
	}
	if alloc.Address != "" && (alloc.Status == StatusReady || alloc.Status == StatusAllocated) {
		return alloc, nil
	}
	err = fmt.Errorf("fleet: the backend returned no usable server (status %q, address %q)", alloc.Status, alloc.Address)
	if alloc.BackendRef == "" {
		return nil, err
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer cancel()
	stopErr := m.timed(stopCtx, t, func(ctx context.Context) error {
		return t.backend.Deallocate(ctx, t.conn, id, alloc.BackendRef)
	})
	if stopErr != nil && !errors.Is(stopErr, ErrNotFound) {
		return alloc, errors.Join(err, fmt.Errorf("fleet: stop server %q: %w", alloc.BackendRef, stopErr))
	}
	return nil, err
}

// endBadAnswer stops the server of an answer that checkAnswer refused, by its
// reference when checkBackendRef accepts the reference. It returns an
// allocation with that reference only when the stop failed, so the row keeps
// it for the cleanup job. The error wraps errBadAnswer, and ErrConnectionPlugin
// on a connection.
func (m *Manager) endBadAnswer(ctx context.Context, t target, id AllocationID, ref string, cause error) (*Allocation, error) {
	slog.Error("fleet: the backend returned an answer that this server does not accept; the server is stopped",
		"allocation_id", int64(id), "backend", t.name, "reason", cause.Error())
	err := cause
	if t.conn != nil {
		err = fmt.Errorf("%w: %w", ErrConnectionPlugin, cause)
	}
	if ref == "" || checkBackendRef(ref) != nil {
		return nil, err
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer cancel()
	stopErr := m.timed(stopCtx, t, func(ctx context.Context) error {
		return t.backend.Deallocate(ctx, t.conn, id, ref)
	})
	if stopErr != nil && !errors.Is(stopErr, ErrNotFound) {
		return &Allocation{BackendRef: ref}, errors.Join(err, fmt.Errorf("fleet: stop server %q: %w", ref, stopErr))
	}
	return nil, err
}

// markFailed also works when ctx has ended: the row must not stay pending
// after the caller left.
func (m *Manager) markFailed(ctx context.Context, t target, id AllocationID, backendRef string, mayRun bool, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer cancel()
	if err := m.store.MarkFailed(ctx, id, backendRef, mayRun); err != nil {
		logNotLive(id, t, err)
		return err
	}
	m.appendEvent(ctx, id, StatusFailed, "", t.text(cause))
	return nil
}

// logNotLive logs a row of a server that can still run which no write made
// live again: no job will stop that server.
func logNotLive(id AllocationID, t target, err error) {
	if errors.Is(err, ErrRowNotLive) {
		slog.Error("fleet: a server of a start can still run, and its row is not live; stop the server by hand",
			"allocation_id", int64(id), "backend", t.name)
	}
}

// deleteWithoutServer drops the pending row of a start that made no server.
// A full fleet is tried again and again, so a row for each try would fill the
// table.
func (m *Manager) deleteWithoutServer(ctx context.Context, id AllocationID) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer cancel()
	if err := m.store.DeletePendingWithoutRef(ctx, id); err != nil {
		return fmt.Errorf("fleet: delete allocation %d: %w", id, err)
	}
	return nil
}

func (m *Manager) cleanupAfterMarkReadyFailure(ctx context.Context, t target, id AllocationID, alloc *Allocation, markReadyErr error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	deallocateErr := m.timed(cleanupCtx, t, func(ctx context.Context) error {
		return t.backend.Deallocate(ctx, t.conn, id, alloc.BackendRef)
	})
	cancel()

	// The ref is chosen by the plugin, so a connection row names no ref.
	errMessage := fmt.Sprintf("mark ready failed: %v; backend_ref=%q", markReadyErr, alloc.BackendRef)
	if t.conn != nil {
		errMessage = "mark ready failed"
	}
	leftRef := ""
	if deallocateErr != nil && !errors.Is(deallocateErr, ErrNotFound) {
		leftRef = alloc.BackendRef
		errMessage += "; backend deallocate failed: " + t.text(deallocateErr)
	}

	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer persistCancel()
	// With a server left, a row that was ended while the start ran (no
	// reference) comes back live, so the cleanup job stops that server.
	if err := m.store.MarkFailed(persistCtx, id, leftRef, leftRef != ""); err != nil {
		logNotLive(id, t, err)
		errMessage += fmt.Sprintf("; mark failed: %v", err)
	}
	m.appendEvent(persistCtx, id, StatusFailed, alloc.Address, errMessage)
}

// appendEvent is fire-and-forget — event-log failures must not block the
// allocator's hot path. The control panel renders "no events yet" if the table is
// empty for any reason.
func (m *Manager) appendEvent(ctx context.Context, id AllocationID, status Status, address, errMsg string) {
	_ = m.store.AppendEvent(ctx, id, status, address, errMsg)
}

// Deallocate releases the backend resource and marks the row shutdown.
// Errors from the backend bubble up; the store update happens only on
// backend success so we don't lose the ability to retry shutdown. A pending
// row with no backend ref (the process stopped during the backend call, or
// the call still runs) is released only while it is still pending with no
// ref. If MarkReady commits first, the row is read again and the server of
// its ref is stopped before the release. If the release commits first,
// MarkReady fails on the released row and the allocate frees the server.
func (m *Manager) Deallocate(ctx context.Context, id AllocationID) error {
	a, err := m.store.Get(ctx, id)
	if err != nil {
		return err
	}
	label := a.Metadata[ResolutionLabel]
	if a.Status == StatusShutdown || (a.Status == StatusFailed && label == "" && a.BackendRef == "") {
		return nil
	}
	if notUsed(a) {
		return fmt.Errorf("%w: allocation %d", ErrRowNotStoppable, id)
	}
	if a.Status == StatusPending && a.BackendRef == "" && time.Since(a.RequestedAt) < m.staleStartAge() {
		return fmt.Errorf("%w: allocation %d", ErrStartInProgress, id)
	}
	t, err := m.stopTarget(ctx, a)
	if err != nil {
		return err
	}
	// The saved reference first: the label search looks where the fleet template
	// points now, and it can fail while the server of the reference still runs.
	if a.BackendRef != "" {
		if err := m.stopServer(ctx, t, id, a.BackendRef); err != nil {
			return err
		}
	}
	labelErr := ErrUnsupported
	if label != "" {
		labelErr = m.stopByLabel(ctx, t, a, label)
	}
	if labelErr != nil && !errors.Is(labelErr, ErrUnsupported) {
		return fmt.Errorf("allocation %d requires resolution cleanup: %w", id, labelErr)
	}
	if labelErr != nil && a.BackendRef == "" && label != "" && !strings.HasPrefix(label, manualResolution) {
		return fmt.Errorf("allocation %d requires resolution cleanup: %w", id, labelErr)
	}
	// With no label search, a plugin can still know the server by the
	// allocation id alone.
	if a.BackendRef == "" && labelErr != nil {
		if err := m.stopServer(ctx, t, id, ""); err != nil {
			return err
		}
	}
	return m.release(ctx, t, id, a)
}

// stopByLabel stops each server that carries the label of the allocation. It
// returns ErrUnsupported when there is no such search: the backend has none,
// or the fleet template is gone and the row has a reference instead. On the
// platform default it searches where the server started: the namespace of
// the start (StartNamespaceKey) wins over the fleet config now. A sealed
// config of a fleet that moved to a connection is for the connection only and
// never goes. On a connection it reads no fleet: the plugin searches the
// connection of the row, whose locked fields do not change while the row is
// not released.
func (m *Manager) stopByLabel(ctx context.Context, t target, a *Allocation, label string) error {
	cleaner, ok := t.backend.(ResolutionCleaner)
	if !ok {
		return ErrUnsupported
	}
	var cfg map[string]string
	if t.conn == nil {
		f, err := m.fleets.GetByID(ctx, a.FleetID)
		if errors.Is(err, ErrFleetNotFound) && a.BackendRef != "" {
			return ErrUnsupported
		}
		if err != nil {
			return err
		}
		// A fleet that moved to a connection has a sealed config for that
		// connection only: the platform backend searches by project and
		// label with no config. A plain config goes as before.
		if f.ConnectionID == nil || !ConfigIsSecret(f.Backend) {
			if cfg, err = f.OpenedConfig(ctx); err != nil {
				return err
			}
		}
		cfg = withStartNamespace(cfg, a.Metadata)
	}
	err := m.limited(ctx, t, func(ctx context.Context) error {
		return cleaner.CleanupResolution(ctx, t.conn, a.ProjectID, label, cfg)
	})
	if err != nil && !errors.Is(err, ErrNotFound) {
		return t.safe(err)
	}
	return nil
}

// withStartNamespace returns cfg with the namespace of the start from the row
// metadata. An empty recorded value is a start in the default namespace, so
// cfg has no namespace. A row with no key (an earlier release, or a secret
// config) keeps cfg.
func withStartNamespace(cfg, metadata map[string]string) map[string]string {
	ns, ok := metadata[StartNamespaceKey]
	if !ok {
		return cfg
	}
	out := maps.Clone(cfg)
	if ns == "" {
		delete(out, "namespace")
		return out
	}
	if out == nil {
		out = map[string]string{}
	}
	out["namespace"] = ns
	return out
}

// StopServer stops a server of the platform default backend and changes no
// row. A server that is already gone is the same as one that was stopped.
func (m *Manager) StopServer(ctx context.Context, id AllocationID, ref string) error {
	if m.backend == nil {
		return ErrNoPlatformDefault
	}
	return m.stopServer(ctx, target{backend: m.backend, name: m.backend.Name()}, id, ref)
}

func (m *Manager) stopServer(ctx context.Context, t target, id AllocationID, ref string) error {
	err := m.limited(ctx, t, func(ctx context.Context) error {
		return t.backend.Deallocate(ctx, t.conn, id, ref)
	})
	if err == nil || errors.Is(err, ErrNotFound) {
		return nil
	}
	out := fmt.Errorf("fleet: backend deallocate: %w", t.safe(err))
	if t.conn == nil || !errors.Is(err, ErrConnectionNotUsed) {
		return out
	}
	// The plugin answered the stop without the connection of the row, so no
	// stop of this host can end the server. The mark keeps the later stops
	// from sending calls; a platform admin ends the row.
	slog.Error("fleet: the plugin answered a stop without the connection of the row; a platform operator must release it",
		"allocation_id", int64(id), "connection_id", t.conn.ID, "backend_ref", ref)
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer cancel()
	if markErr := m.store.MarkNotUsed(markCtx, id, ref); markErr != nil {
		return errors.Join(out, fmt.Errorf("fleet: mark failed: %w", markErr))
	}
	m.appendEvent(markCtx, id, StatusFailed, "", t.text(err))
	return out
}

// release marks the row shutdown after its backend resource is gone. A row
// read as pending with no ref is released only while it stays so. If it
// changed (MarkReady, MarkFailed or another release), it is read again once,
// and the server of its new ref is stopped before the release. A row that
// another release ended first gets no second event and no commit hook.
func (m *Manager) release(ctx context.Context, t target, id AllocationID, a *Allocation) error {
	if a.Status == StatusPending && a.BackendRef == "" {
		released, err := m.store.ReleasePendingWithoutRef(ctx, id)
		if err != nil {
			return err
		}
		if released {
			m.appendEvent(ctx, id, StatusShutdown, "", "")
			return nil
		}
		if a, err = m.store.Get(ctx, id); err != nil {
			return err
		}
		if a.Status.IsTerminal() {
			return nil
		}
		if err := m.stopServer(ctx, t, id, a.BackendRef); err != nil {
			return err
		}
	}
	released, err := m.store.Release(ctx, id)
	if err != nil {
		return err
	}
	// Not released: another release ended the row first. It wrote the
	// event; the row is ended, as for a row read ended above.
	if released {
		m.appendEvent(ctx, id, StatusShutdown, a.Address, "")
	}
	return nil
}

// Watch pipes the backend's StatusUpdate stream to the caller. It does not
// re-emit historical state — the caller should pair Watch with a Get for a
// consistent initial snapshot. It watches on the connection of the row. A
// stream is open for long, so it takes a watch slot of the connection, not a
// call slot, and no call timeout. An address that checkAddress refuses is
// not passed on; the status of the update is.
func (m *Manager) Watch(ctx context.Context, id AllocationID) (<-chan StatusUpdate, error) {
	a, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	t, err := m.stopTarget(ctx, a)
	if err != nil {
		return nil, err
	}
	release := func() {}
	if t.conn != nil {
		var ok bool
		if release, ok = m.watches.tryAcquire(t.conn.ID); !ok {
			return nil, fmt.Errorf("fleet: watch allocation %d: %w", id, ErrConnectionBusy)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	in, err := t.backend.Watch(ctx, t.conn, id, a.BackendRef)
	if err != nil {
		cancel()
		release()
		return nil, t.safe(err)
	}
	out := make(chan StatusUpdate)
	go func() {
		defer release()
		defer cancel()
		defer close(out)
		for u := range in {
			if checkAddress(u.Address) != nil {
				u.Address = ""
			}
			select {
			case out <- u:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// Get returns the persisted view of an allocation.
func (m *Manager) Get(ctx context.Context, id AllocationID) (*Allocation, error) {
	return m.store.Get(ctx, id)
}

// List returns the most recent allocations for a project. Pagination is
// 0-based; total is the row count for the same filter (so callers can render
// "N of M").
func (m *Manager) List(ctx context.Context, projectID int64, includeTerminal bool, limit, offset int) ([]*Allocation, int64, error) {
	return m.store.List(ctx, projectID, includeTerminal, limit, offset)
}

// ListEvents returns the most recent ring-buffer entries for an allocation.
func (m *Manager) ListEvents(ctx context.Context, id AllocationID, limit int) ([]Event, error) {
	return m.store.ListEvents(ctx, id, limit)
}

// BackendsForTenant lists backends used by the current tenant's allocations
// alongside the running count.
func (m *Manager) BackendsForTenant(ctx context.Context) ([]BackendStats, error) {
	return m.store.BackendsForTenant(ctx)
}

// DefaultBackend returns the platform default backend (FLEET_BACKEND), nil
// when there is none. The control panel uses it for live health probes
// (HealthCheck) and to surface the configured backend name on the backends
// page. A caller must check for nil.
func (m *Manager) DefaultBackend() Backend {
	return m.backend
}

// ConnectionAdmin returns the connection writes of the project plugins. It
// is nil when this server loads no project plugin.
func (m *Manager) ConnectionAdmin() *ConnectionAdmin { return m.opts.ConnectionAdmin }

// Fleets exposes the fleet template store. Used by the matchmaker HTTP
// handler to resolve a fleet name to an id, and by the control panel fleets
// CRUD pages. Tenant scoping happens inside the store via RLS.
func (m *Manager) Fleets() FleetStore { return m.fleets }

// FleetAdmin returns the Postgres fleet store, which runs the fleet writes
// with the cipher it holds. It is nil when the manager runs on another
// FleetStore (tests); its writes then answer an error.
func (m *Manager) FleetAdmin() *PostgresFleetStore {
	s, _ := m.fleets.(*PostgresFleetStore)
	return s
}

func defaultBackoff(attempt int) time.Duration {
	d := 100 * time.Millisecond
	for i := 1; i < attempt; i++ {
		d *= 2
	}
	return d
}
