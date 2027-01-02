package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// PostgresStore is the production Store. It reads tenant_id from context via
// db.Pool.Q and never accepts a TenantID parameter directly — RLS is the
// final boundary, and bypassing it via explicit tenant args is a footgun we
// keep out of the API.
type PostgresStore struct {
	pool *db.Pool
	// Grants reads the dedicated_servers and fleet_connections grants in the
	// insert transaction of a start on a connection. With none, such a start
	// is refused.
	Grants TxGrantReader
}

// NewPostgresStore returns a Store bound to the given pool.
func NewPostgresStore(pool *db.Pool) *PostgresStore {
	return &PostgresStore{pool: pool}
}

// InsertPending creates a row in state 'pending'. The caller is expected to
// follow up with MarkReady or MarkFailed. In one transaction: the project
// lock (always), with ref the second read of the connection and of its grant,
// with req.MaxLive above 0 the count of every unreleased row of the project,
// then the insert with the connection id. With ref it returns the connection
// row that it read, credentials still sealed.
func (s *PostgresStore) InsertPending(ctx context.Context, req AllocationRequest, backend string, ref *ConnectionRef) (AllocationID, *Connection, error) {
	meta, err := encodeLabels(rowMetadata(req))
	if err != nil {
		return 0, nil, err
	}
	var id AllocationID
	var conn *Connection
	err = s.pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		// Always, also with no limit: a delete or a change of a connection
		// takes the same lock before its check, so it commits before the
		// read below or waits until this row is in.
		if err := q.LockProjectForAllocationCap(ctx, req.ProjectID); err != nil {
			return err
		}
		var connID *int64
		if ref != nil {
			c, err := s.recheckConnection(ctx, tx, req, *ref)
			if err != nil {
				return err
			}
			conn, connID = c, &c.ID
		}
		if req.MaxLive > 0 {
			n, err := q.CountUnreleasedAllocationsForProject(ctx, req.ProjectID)
			if err != nil {
				return err
			}
			if n >= int64(req.MaxLive) {
				return ErrLiveAllocationLimit
			}
		}
		row, qerr := q.CreatePendingAllocation(ctx, sqlcgen.CreatePendingAllocationParams{
			ProjectID:    req.ProjectID,
			FleetID:      &req.FleetID,
			Backend:      backend,
			Region:       req.Region,
			Metadata:     meta,
			ConnectionID: connID,
		})
		if qerr != nil {
			return qerr
		}
		id = AllocationID(row.ID)
		return nil
	})
	if err != nil {
		return 0, nil, fmt.Errorf("fleet: insert pending: %w", err)
	}
	return id, conn, nil
}

// recheckConnection is the second read of a start, under the project lock:
// the connection must still be live in the project and tenant, with the
// locked version that the first read found, and the dedicated_servers and
// fleet_connections grants must still be on. The grants are read in tx with
// no cache.
func (s *PostgresStore) recheckConnection(ctx context.Context, tx pgx.Tx, req AllocationRequest, ref ConnectionRef) (*Connection, error) {
	row, err := sqlcgen.New(tx).GetFleetConnection(ctx, sqlcgen.GetFleetConnectionParams{ProjectID: req.ProjectID, ID: ref.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConnectionGone
	}
	if err != nil {
		return nil, err
	}
	c, err := connectionRowToModel(row)
	if err != nil {
		return nil, err
	}
	if err := checkRechecked(c, req, ref); err != nil {
		return nil, err
	}
	if s.Grants == nil {
		return nil, fmt.Errorf("%w: no grant reader", ErrFeatureRevoked)
	}
	for _, feature := range connectionFeatures {
		granted, err := s.Grants.FeatureGrantedTx(ctx, tx, req.TenantID, req.ProjectID, feature)
		if err != nil {
			return nil, err
		}
		if !granted {
			return nil, featureOff(feature)
		}
	}
	return c, nil
}

// checkRechecked compares the connection of the second read with the start:
// the tenant and the project again (the query and row level security filter
// them too), and the locked version of the first read.
func checkRechecked(c *Connection, req AllocationRequest, ref ConnectionRef) error {
	if c.TenantID != req.TenantID || c.ProjectID != req.ProjectID {
		return ErrConnectionGone
	}
	if c.LockedVersion != ref.LockedVersion {
		return ErrConnectionChanged
	}
	return nil
}

type commitHookKey struct{}

// CommitHook runs inside the transaction that marks an allocation ready or
// released, so a row such as an audit row commits or rolls back with it.
type CommitHook func(ctx context.Context, tx pgx.Tx, id AllocationID) error

// WithCommitHook returns a context whose allocate or deallocate runs hook in
// the transaction of the final row change. If the hook fails, the change
// rolls back and the manager handles it as a failed row change.
func WithCommitHook(ctx context.Context, hook CommitHook) context.Context {
	return context.WithValue(ctx, commitHookKey{}, hook)
}

func runCommitHook(ctx context.Context, tx pgx.Tx, id AllocationID) error {
	hook, ok := ctx.Value(commitHookKey{}).(CommitHook)
	if !ok {
		return nil
	}
	return hook(ctx, tx, id)
}

// MarkReady flips a pending row to 'ready' and stamps backend_ref + address. It
// returns an error when the row is no longer pending, so the manager frees the
// server instead of reviving a released row.
func (s *PostgresStore) MarkReady(ctx context.Context, id AllocationID, backendRef, address string) error {
	return s.pool.Q(ctx, func(tx pgx.Tx) error {
		n, err := sqlcgen.New(tx).MarkAllocationReady(ctx, sqlcgen.MarkAllocationReadyParams{
			ID:         int64(id),
			BackendRef: backendRef,
			Address:    address,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("allocation %d: %w", id, ErrNotPending)
		}
		return runCommitHook(ctx, tx, id)
	})
}

// MarkFailed is invoked once the manager has exhausted its retries. With
// mayRun, a row that changes not is ErrRowNotLive.
func (s *PostgresStore) MarkFailed(ctx context.Context, id AllocationID, backendRef string, mayRun bool) error {
	return s.pool.Q(ctx, func(tx pgx.Tx) error {
		n, err := sqlcgen.New(tx).MarkAllocationFailed(ctx, sqlcgen.MarkAllocationFailedParams{ID: int64(id), BackendRef: backendRef, MayRun: mayRun})
		if err == nil && n == 0 && mayRun {
			return fmt.Errorf("allocation %d: %w", id, ErrRowNotLive)
		}
		return err
	})
}

// MarkNotUsed keeps the row failed and live with the reference, with the mark
// of a start that did not use its connection. A row that changes not is
// ErrRowNotLive.
func (s *PostgresStore) MarkNotUsed(ctx context.Context, id AllocationID, backendRef string) error {
	return s.pool.Q(ctx, func(tx pgx.Tx) error {
		n, err := sqlcgen.New(tx).MarkAllocationNotUsed(ctx, sqlcgen.MarkAllocationNotUsedParams{ID: int64(id), BackendRef: backendRef})
		if err == nil && n == 0 {
			return fmt.Errorf("allocation %d: %w", id, ErrRowNotLive)
		}
		return err
	})
}

// Release marks the row 'shutdown' and stamps released_at, only while it is
// not released. It reports false when another release ended the row first;
// the commit hook then does not run, so no second audit row is written.
func (s *PostgresStore) Release(ctx context.Context, id AllocationID) (bool, error) {
	released := false
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		n, err := sqlcgen.New(tx).ReleaseAllocation(ctx, int64(id))
		if err != nil || n == 0 {
			return err
		}
		released = true
		return runCommitHook(ctx, tx, id)
	})
	return released && err == nil, err
}

// ReleasePendingWithoutRef marks the row 'shutdown' only while it is pending
// with no backend ref. It reports false when the row changed first
// (MarkReady, MarkFailed or another release). The commit hook runs only when
// the row is released.
func (s *PostgresStore) ReleasePendingWithoutRef(ctx context.Context, id AllocationID) (bool, error) {
	released := false
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		n, err := sqlcgen.New(tx).ReleasePendingAllocationWithoutRef(ctx, int64(id))
		if err != nil || n == 0 {
			return err
		}
		released = true
		return runCommitHook(ctx, tx, id)
	})
	return released && err == nil, err
}

// DeletePendingWithoutRef deletes the row and its events only while it is
// pending with no backend ref. It runs no commit hook, because no server
// started.
func (s *PostgresStore) DeletePendingWithoutRef(ctx context.Context, id AllocationID) error {
	return s.pool.Q(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).DeletePendingAllocationWithoutRef(ctx, int64(id))
	})
}

// Get returns the persisted view of an allocation.
func (s *PostgresStore) Get(ctx context.Context, id AllocationID) (*Allocation, error) {
	var alloc *Allocation
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		row, qerr := sqlcgen.New(tx).GetAllocation(ctx, int64(id))
		if qerr != nil {
			if errors.Is(qerr, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return qerr
		}
		converted, cerr := rowToAllocation(row)
		if cerr != nil {
			return cerr
		}
		alloc = converted
		return nil
	})
	if err != nil {
		return nil, err
	}
	return alloc, nil
}

// List returns the most recent allocations for a project. The total is the
// highest row position known from this fetch; callers that request limit+1 can
// trim the extra row and infer whether another page exists without a companion
// COUNT(*).
func (s *PostgresStore) List(ctx context.Context, projectID int64, includeTerminal bool, limit, offset int) ([]*Allocation, int64, error) {
	var (
		out   []*Allocation
		total int64
	)
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		rows, err := q.ListAllocationsForProject(ctx, sqlcgen.ListAllocationsForProjectParams{
			ProjectID:       projectID,
			IncludeTerminal: includeTerminal,
			Lim:             toInt32(limit),
			Off:             toInt32(offset),
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			converted, cerr := rowToAllocation(sqlcgen.GetAllocationRow(row))
			if cerr != nil {
				return cerr
			}
			out = append(out, converted)
		}
		total = int64(offset + len(out))
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// AppendEvent inserts one row on the per-allocation ring buffer. The trim
// trigger keeps history bounded so callers don't need to prune.
func (s *PostgresStore) AppendEvent(ctx context.Context, id AllocationID, status Status, address, errMessage string) error {
	return s.pool.Q(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).InsertAllocationEvent(ctx, sqlcgen.InsertAllocationEventParams{
			AllocationID: int64(id),
			Status:       sqlcgen.AllocationStatus(status.String()),
			Address:      address,
			ErrMessage:   errMessage,
		})
	})
}

// ListEvents returns the most recent ring-buffer entries (newest first).
func (s *PostgresStore) ListEvents(ctx context.Context, id AllocationID, limit int) ([]Event, error) {
	var out []Event
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		rows, err := sqlcgen.New(tx).ListAllocationEvents(ctx, sqlcgen.ListAllocationEventsParams{
			AllocationID: int64(id),
			Lim:          toInt32(limit),
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			status, perr := ParseStatus(row.Status)
			if perr != nil {
				return perr
			}
			out = append(out, Event{
				ID:           row.ID,
				AllocationID: AllocationID(row.AllocationID),
				Status:       status,
				Address:      row.Address,
				ErrMessage:   row.ErrMessage,
				CreatedAt:    row.CreatedAt.Time,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// BackendsForTenant lists distinct backends seen by this tenant and how
// many allocation rows each one owns.
func (s *PostgresStore) BackendsForTenant(ctx context.Context) ([]BackendStats, error) {
	var out []BackendStats
	err := s.pool.Q(ctx, func(tx pgx.Tx) error {
		rows, err := sqlcgen.New(tx).ListAllocationBackendsForTenant(ctx)
		if err != nil {
			return err
		}
		for _, row := range rows {
			out = append(out, BackendStats{Name: row.Backend, AllocationCount: row.AllocationCount})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func rowToAllocation(row sqlcgen.GetAllocationRow) (*Allocation, error) {
	status, err := ParseStatus(row.Status)
	if err != nil {
		return nil, err
	}
	labels, err := decodeLabels(row.Metadata)
	if err != nil {
		return nil, err
	}
	var fleetID int64
	if row.FleetID != nil {
		fleetID = *row.FleetID
	}
	return &Allocation{
		ID:           AllocationID(row.ID),
		TenantID:     row.TenantID,
		ProjectID:    row.ProjectID,
		FleetID:      fleetID,
		Backend:      row.Backend,
		BackendRef:   row.BackendRef,
		Region:       row.Region,
		Address:      row.Address,
		Status:       status,
		Metadata:     labels,
		ConnectionID: row.ConnectionID,
		RequestedAt:  row.RequestedAt.Time,
	}, nil
}

// toInt32 clamps a non-negative int down to int32, capping at math.MaxInt32.
// All callers come from pagination params already validated upstream so the
// clamp is defensive — kept here to satisfy gosec G115 cleanly.
func toInt32(n int) int32 {
	if n < 0 {
		return 0
	}
	if int64(n) > int64(math.MaxInt32) {
		return math.MaxInt32
	}
	return int32(n)
}

// StartNamespaceKey is a row metadata key: the namespace of the plain
// config that the start sent, empty when the config had none (the default
// namespace of the backend). The label search of the platform default looks
// there, also after the fleet moved or its namespace changed. A row of an
// earlier release, or of a secret config, has no such key. It is never a
// label of the server.
const StartNamespaceKey = "ggscale.dev/start-namespace"

// rowMetadata is the metadata of the row of a start: the labels of req, and
// for a plain config the namespace of the config, also when it is empty. A
// request label never sets StartNamespaceKey.
func rowMetadata(req AllocationRequest) map[string]string {
	record := !ConfigIsSecret(req.Backend)
	if _, set := req.Labels[StartNamespaceKey]; !set && !record {
		return req.Labels
	}
	out := maps.Clone(req.Labels)
	delete(out, StartNamespaceKey)
	if record {
		if out == nil {
			out = map[string]string{}
		}
		out[StartNamespaceKey] = req.Config["namespace"]
	}
	return out
}

func encodeLabels(m map[string]string) ([]byte, error) {
	if len(m) == 0 {
		return []byte("{}"), nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("fleet: encode labels: %w", err)
	}
	return b, nil
}

func decodeLabels(b []byte) (map[string]string, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var out map[string]string
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("fleet: decode labels: %w", err)
	}
	return out, nil
}
