package fleet

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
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
	InsertPending(ctx context.Context, req AllocationRequest, backend string) (AllocationID, error)
	MarkReady(ctx context.Context, id AllocationID, backendRef, address string) error
	// MarkFailed ends the row. backendRef names a server that can still run;
	// an empty one keeps the stored ref. With mayRun the row stays live, so
	// that it counts for the limit and the cleanup job stops the server.
	MarkFailed(ctx context.Context, id AllocationID, backendRef string, mayRun bool) error
	// MarkReady and Release must run the commit hook of ctx (see
	// WithCommitHook) in the transaction of the row change.
	Release(ctx context.Context, id AllocationID) error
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
}

// Manager is the matchmaker-facing entry point to the fleet subsystem. One
// Manager binds to one backend; the host swaps backends by constructing a
// different Manager during startup. The fleet store is consulted on every
// Allocate so per-template config (image, agones fleet name, plugin opaque
// config) can change without restarting the manager.
type Manager struct {
	store   Store
	fleets  FleetStore
	backend Backend
	opts    ManagerOptions
}

// NewManager wires a Manager around the provided allocation store, fleet
// template store, and backend. The backend's Name() is matched against each
// fleet's stored backend on Allocate; mismatches fail closed so an operator
// running ggscale with FLEET_BACKEND=plugin:agones can't accidentally route
// allocations through the template of another plugin.
func NewManager(store Store, fleets FleetStore, backend Backend, opts ManagerOptions) *Manager {
	cfg := opts
	if cfg.Clock == nil {
		cfg.Clock = defaultBackoff
	}
	return &Manager{store: store, fleets: fleets, backend: backend, opts: cfg}
}

// ErrFleetRequired is returned by Allocate when the request omits FleetID.
var ErrFleetRequired = errors.New("fleet: AllocationRequest.FleetID is required")

// ErrFleetBackendMismatch is returned by Allocate when the fleet's backend
// field doesn't match the configured manager backend.
var ErrFleetBackendMismatch = errors.New("fleet: fleet backend does not match the configured backend")

// ErrStartedByOtherBackend is returned by Deallocate for a server that another
// backend started. This one cannot stop it, so the row stays.
var ErrStartedByOtherBackend = errors.New("fleet: another fleet backend started this server")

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
	if !BackendMatches(f.Backend, m.backend.Name()) {
		return nil, fmt.Errorf("%w: fleet %q wants %q, manager runs %q",
			ErrFleetBackendMismatch, f.Name, f.Backend, m.backend.Name())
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

	id, err := m.store.InsertPending(ctx, req, m.backend.Name())
	if err != nil {
		return nil, fmt.Errorf("fleet: insert pending: %w", err)
	}
	// The insert checked the caller. A server can start now, so the writes that
	// follow must work also when the session of the caller ends.
	ctx = db.WithoutTxCheck(ctx)
	m.appendEvent(ctx, id, StatusPending, "", "")

	var lastErr error
	var leftRef string
	mayRun := false
	for attempt := 0; attempt <= m.opts.Retries; attempt++ {
		if attempt > 0 {
			if d := m.opts.Clock(attempt); d > 0 {
				select {
				case <-ctx.Done():
					_ = m.markFailed(ctx, id, "", false, ctx.Err())
					return nil, ctx.Err()
				case <-time.After(d):
				}
			}
		}
		alloc, err := m.backendAllocate(ctx, id, req)
		if err == nil {
			if err := m.store.MarkReady(ctx, id, alloc.BackendRef, alloc.Address); err != nil {
				m.cleanupAfterMarkReadyFailure(ctx, id, alloc, err)
				return nil, fmt.Errorf("fleet: mark ready: %w", err)
			}
			alloc.ID = id
			alloc.TenantID = req.TenantID
			alloc.ProjectID = req.ProjectID
			alloc.FleetID = req.FleetID
			alloc.Backend = m.backend.Name()
			alloc.Region = req.Region
			alloc.Status = StatusReady
			m.appendEvent(ctx, id, StatusReady, alloc.Address, "")
			return alloc, nil
		}
		// After an earlier try, the row stays: a lost start can still make a
		// server, and the cleanup job stops only servers that have a row.
		if attempt == 0 && errors.Is(err, ErrCapacity) {
			return nil, errors.Join(err, m.deleteWithoutServer(ctx, id))
		}
		lastErr = err
		if alloc != nil {
			leftRef = alloc.BackendRef
		}
		// The try can have started a server and lost the answer. Without a
		// cleanup, one more try could leave one more server.
		if cleanupErr := m.cleanupTry(ctx, req); cleanupErr != nil {
			lastErr = errors.Join(err, cleanupErr)
			// Without a label search, the job could not end the row.
			mayRun = leftRef != "" || !errors.Is(cleanupErr, ErrUnsupported)
			break
		}
		leftRef = ""
	}

	if err := m.markFailed(ctx, id, leftRef, mayRun, lastErr); err != nil {
		return nil, errors.Join(lastErr, fmt.Errorf("fleet: mark failed: %w", err))
	}
	return nil, fmt.Errorf("fleet: allocate: %w", lastErr)
}

// cleanupTry stops each server that carries the label of req. It also runs when
// the caller has left.
func (m *Manager) cleanupTry(ctx context.Context, req AllocationRequest) error {
	cleaner, ok := m.backend.(ResolutionCleaner)
	if !ok {
		return ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tryCleanupTimeout)
	defer cancel()
	err := cleaner.CleanupResolution(ctx, nil, req.ProjectID, req.Labels[ResolutionLabel], req.Config)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("fleet: clean up after a failed start: %w", err)
	}
	return nil
}

// backendAllocate starts a server and refuses an answer that players cannot
// use. It stops the server of such an answer. If the stop fails too, it returns
// the server with the error.
func (m *Manager) backendAllocate(ctx context.Context, id AllocationID, req AllocationRequest) (*Allocation, error) {
	alloc, err := m.backend.Allocate(ctx, nil, req)
	if err != nil {
		return nil, err
	}
	if alloc == nil {
		return nil, errors.New("fleet: the backend returned no allocation")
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
	if stopErr := m.backend.Deallocate(stopCtx, nil, id, alloc.BackendRef); stopErr != nil && !errors.Is(stopErr, ErrNotFound) {
		return alloc, errors.Join(err, fmt.Errorf("fleet: stop server %q: %w", alloc.BackendRef, stopErr))
	}
	return nil, err
}

// markFailed also works when ctx has ended: the row must not stay pending
// after the caller left.
func (m *Manager) markFailed(ctx context.Context, id AllocationID, backendRef string, mayRun bool, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer cancel()
	if err := m.store.MarkFailed(ctx, id, backendRef, mayRun); err != nil {
		return err
	}
	m.appendEvent(ctx, id, StatusFailed, "", cause.Error())
	return nil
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

func (m *Manager) cleanupAfterMarkReadyFailure(ctx context.Context, id AllocationID, alloc *Allocation, markReadyErr error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	deallocateErr := m.backend.Deallocate(cleanupCtx, nil, id, alloc.BackendRef)
	cancel()

	errMessage := fmt.Sprintf("mark ready failed: %v; backend_ref=%q", markReadyErr, alloc.BackendRef)
	leftRef := ""
	if deallocateErr != nil && !errors.Is(deallocateErr, ErrNotFound) {
		leftRef = alloc.BackendRef
		errMessage += fmt.Sprintf("; backend deallocate failed: %v", deallocateErr)
	}

	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), allocationCleanupTimeout)
	defer persistCancel()
	if err := m.store.MarkFailed(persistCtx, id, leftRef, leftRef != ""); err != nil {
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
	if a.Backend != m.backend.Name() {
		return fmt.Errorf("%w: allocation %d is of %q, manager runs %q", ErrStartedByOtherBackend, id, a.Backend, m.backend.Name())
	}
	// The saved reference first: the label search looks where the fleet template
	// points now, and it can fail while the server of the reference still runs.
	if a.BackendRef != "" {
		if err := m.StopServer(ctx, id, a.BackendRef); err != nil {
			return err
		}
	}
	labelErr := ErrUnsupported
	if label != "" {
		labelErr = m.stopByLabel(ctx, a, label)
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
		if err := m.StopServer(ctx, id, ""); err != nil {
			return err
		}
	}
	return m.release(ctx, id, a)
}

// stopByLabel stops each server that carries the label of the allocation. It
// returns ErrUnsupported when there is no such search: the backend has none, or
// the fleet template is gone and the row has a reference instead.
func (m *Manager) stopByLabel(ctx context.Context, a *Allocation, label string) error {
	cleaner, ok := m.backend.(ResolutionCleaner)
	if !ok {
		return ErrUnsupported
	}
	f, err := m.fleets.GetByID(ctx, a.FleetID)
	if errors.Is(err, ErrFleetNotFound) && a.BackendRef != "" {
		return ErrUnsupported
	}
	if err != nil {
		return err
	}
	cfg, err := f.OpenedConfig(ctx)
	if err != nil {
		return err
	}
	if err := cleaner.CleanupResolution(ctx, nil, a.ProjectID, label, cfg); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

// StopServer stops the backend resource and changes no row. A server that is
// already gone is the same as one that was stopped.
func (m *Manager) StopServer(ctx context.Context, id AllocationID, ref string) error {
	err := m.backend.Deallocate(ctx, nil, id, ref)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("fleet: backend deallocate: %w", err)
	}
	return nil
}

// release marks the row shutdown after its backend resource is gone. A row
// read as pending with no ref is released only while it stays so. If it
// changed (MarkReady, MarkFailed or another release), it is read again once,
// and the server of its new ref is stopped before the release.
func (m *Manager) release(ctx context.Context, id AllocationID, a *Allocation) error {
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
		if err := m.StopServer(ctx, id, a.BackendRef); err != nil {
			return err
		}
	}
	if err := m.store.Release(ctx, id); err != nil {
		return err
	}
	m.appendEvent(ctx, id, StatusShutdown, a.Address, "")
	return nil
}

// Watch pipes the backend's StatusUpdate stream to the caller. It does not
// re-emit historical state — the caller should pair Watch with a Get for a
// consistent initial snapshot.
func (m *Manager) Watch(ctx context.Context, id AllocationID) (<-chan StatusUpdate, error) {
	a, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.backend.Watch(ctx, nil, id, a.BackendRef)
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

// Backend returns the in-process backend the manager is bound to. The control panel
// uses this for live health probes (HealthCheck) and to surface the configured
// backend name on the backends page.
func (m *Manager) Backend() Backend {
	return m.backend
}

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
