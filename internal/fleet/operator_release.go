package fleet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/projectadmin"
)

// ReleaseReason says why no backend of this server can stop a row.
type ReleaseReason string

// The reasons of an operator release. Each is a state that this server
// cannot leave by itself: the backend set is read at start, a deleted
// connection has no credentials and is never restored, the mark of a start
// that did not use its connection is never removed, and the plugin column
// of a connection is never written after the create. A connection that is
// only unhealthy is none of them: the cleanup job keeps trying it.
const (
	// ReasonBackendNotLoaded: the row is of a backend that this server does
	// not run (FLEET_BACKEND changed or empty, or the plugin of the
	// connection is not in FLEET_PROJECT_PLUGINS).
	ReasonBackendNotLoaded ReleaseReason = "backend_not_loaded"
	// ReasonConnectionNotUsed: the plugin did not run the start, or answered
	// a stop, on the connection of the row.
	ReasonConnectionNotUsed ReleaseReason = "connection_not_used"
	// ReasonConnectionDeleted: the connection of the row is deleted.
	ReasonConnectionDeleted ReleaseReason = "connection_deleted"
	// ReasonConnectionPluginChanged: the connection is of another plugin than
	// the row, so its credentials never go to the plugin of the row.
	ReasonConnectionPluginChanged ReleaseReason = "connection_plugin_changed"
)

const actionOperatorRelease = "fleet.allocation.operator_release"

var (
	// ErrNotPlatformAdmin refuses a caller that is not an active platform
	// admin in a control panel session. A token never is one.
	ErrNotPlatformAdmin = errors.New("fleet: only a platform admin in a control panel session can release a server that this server cannot stop")
	// ErrHostCanStop refuses the release of a row that a backend of this
	// server can stop: the admin uses the normal stop.
	ErrHostCanStop = errors.New("fleet: a backend of this server can stop this server; use the normal stop")
)

// ReleaseCandidate is a row of the admin view of the operator release.
type ReleaseCandidate struct {
	ID           AllocationID
	TenantID     int64
	ProjectID    int64
	Backend      string
	BackendRef   string
	Status       string
	ConnectionID *int64
	RequestedAt  time.Time
	Reason       ReleaseReason
}

// OperatorRelease ends, for a platform admin, a row that no backend of this
// server can stop: the admin confirms that the server is gone. The row then
// no longer counts for the live limit of its project or blocks the delete
// of its connection.
type OperatorRelease struct {
	pool *db.Pool
	m    *Manager
}

// NewOperatorRelease returns the operator release of m.
func NewOperatorRelease(pool *db.Pool, m *Manager) *OperatorRelease {
	return &OperatorRelease{pool: pool, m: m}
}

// Release marks the row released with no plugin call, after it checks that
// actor is an active platform admin (read again in the transaction) and
// that no backend of this server can stop the row. It writes an audit row
// with the admin, the row, its backend, connection and reference, and logs
// the release.
func (r *OperatorRelease) Release(ctx context.Context, tenantID int64, id AllocationID, actor projectadmin.Actor) (ReleaseReason, error) {
	// The caller is checked before any read of the row, so a caller that is
	// not an admin gets one answer for every allocation id.
	if err := r.checkAdmin(ctx, actor); err != nil {
		return "", err
	}
	ctx = db.WithTenant(ctx, tenantID)
	a, err := r.m.store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	reason, err := r.m.unstoppable(ctx, a)
	if err != nil {
		return "", err
	}
	err = r.pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		admin, err := q.IsActivePlatformAdmin(ctx, actor.UserID)
		if err != nil {
			return err
		}
		if !admin {
			return ErrNotPlatformAdmin
		}
		if reason == "" {
			return ErrHostCanStop
		}
		row, err := q.GetAllocationForOperatorRelease(ctx, int64(id))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// The reason was read before the lock; each reason is a state that
		// stays, so only a change of the row itself can void it.
		if row.ReleasedAt.Valid {
			return ErrNotFound
		}
		if row.Backend != a.Backend || !slices.Equal(optional(row.ConnectionID), optional(a.ConnectionID)) {
			return fmt.Errorf("fleet: allocation %d changed; read it again", id)
		}
		n, err := q.ReleaseAllocationByOperator(ctx, int64(id))
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return actor.Audit(ctx, tx, tenantID, a.ProjectID, actionOperatorRelease, strconv.FormatInt(int64(id), 10), map[string]any{
			"backend": a.Backend, "backend_ref": a.BackendRef, "connection_id": a.ConnectionID,
			"reason": string(reason), "status": a.Status.String(),
		})
	})
	if err != nil {
		return "", fmt.Errorf("fleet: operator release of allocation %d: %w", id, err)
	}
	slog.Warn("fleet: a platform admin released a server that this server cannot stop",
		"allocation_id", int64(id), "tenant_id", tenantID, "project_id", a.ProjectID, "admin_user_id", actor.UserID,
		"backend", a.Backend, "backend_ref", a.BackendRef, "reason", string(reason))
	r.m.appendEvent(ctx, id, StatusShutdown, "", "released by a platform admin: "+string(reason))
	return reason, nil
}

// checkAdmin refuses a token, and a user who is not an active platform
// admin. control_panel_users has no row level security.
func (r *OperatorRelease) checkAdmin(ctx context.Context, actor projectadmin.Actor) error {
	if actor.TokenID != 0 || actor.UserID == 0 {
		return ErrNotPlatformAdmin
	}
	return r.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		admin, err := sqlcgen.New(tx).IsActivePlatformAdmin(ctx, actor.UserID)
		if err != nil {
			return err
		}
		if !admin {
			return ErrNotPlatformAdmin
		}
		return nil
	})
}

func optional(v *int64) []int64 {
	if v == nil {
		return nil
	}
	return []int64{*v}
}

// List returns at most limit unreleased rows, of every tenant in id order,
// that this server may not be able to stop, for the admin view. Release
// decides each row again.
func (r *OperatorRelease) List(ctx context.Context, actor projectadmin.Actor, limit int) ([]ReleaseCandidate, error) {
	if err := r.checkAdmin(ctx, actor); err != nil {
		return nil, fmt.Errorf("fleet: list release candidates: %w", err)
	}
	limit = min(max(limit, 1), 1000)
	var tenants []int64
	if err := r.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT id FROM tenants ORDER BY id")
		if err != nil {
			return err
		}
		tenants, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	}); err != nil {
		return nil, fmt.Errorf("fleet: list release candidates: %w", err)
	}
	defaults := []string{}
	if r.m.backend != nil {
		defaults = append(defaults, r.m.backend.Name())
	}
	projects := []string{}
	if r.m.opts.Connections != nil {
		projects = slices.Sorted(maps.Keys(r.m.opts.ProjectBackends))
	}
	var out []ReleaseCandidate
	for _, tenant := range tenants {
		if len(out) >= limit {
			break
		}
		tctx := db.WithTenant(ctx, tenant)
		var rows []sqlcgen.ListOperatorReleaseCandidatesRow
		if err := r.pool.Q(tctx, func(tx pgx.Tx) error {
			var err error
			rows, err = sqlcgen.New(tx).ListOperatorReleaseCandidates(tctx, sqlcgen.ListOperatorReleaseCandidatesParams{
				DefaultBackends: defaults, ProjectBackends: projects, RowLimit: int32(limit - len(out)), // #nosec G115 -- bounded
			})
			return err
		}); err != nil {
			return nil, fmt.Errorf("fleet: list release candidates of tenant %d: %w", tenant, err)
		}
		for _, row := range rows {
			out = append(out, ReleaseCandidate{
				ID: AllocationID(row.ID), TenantID: row.TenantID, ProjectID: row.ProjectID, Backend: row.Backend,
				BackendRef: row.BackendRef, Status: row.Status, ConnectionID: row.ConnectionID,
				RequestedAt: row.RequestedAt.Time, Reason: candidateReason(row),
			})
		}
	}
	return out, nil
}

func candidateReason(row sqlcgen.ListOperatorReleaseCandidatesRow) ReleaseReason {
	switch {
	case row.NotUsed:
		return ReasonConnectionNotUsed
	case row.ConnectionDeleted:
		return ReasonConnectionDeleted
	}
	return ReasonBackendNotLoaded
}

// unstoppable is why no backend of this server can stop a, or "" when one
// can. It uses the checks of the stop itself, so the release never ends a
// row that the normal stop could end. Any other error (a read that failed,
// credentials that do not open) is returned: it is not shown to stay.
func (m *Manager) unstoppable(ctx context.Context, a *Allocation) (ReleaseReason, error) {
	if notUsed(a) {
		return ReasonConnectionNotUsed, nil
	}
	_, err := m.stopTarget(ctx, a)
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, ErrDefaultBackendNotRun), errors.Is(err, ErrProjectPluginNotServed):
		return ReasonBackendNotLoaded, nil
	case errors.Is(err, ErrConnectionPluginChanged):
		return ReasonConnectionPluginChanged, nil
	case errors.Is(err, ErrStopConnectionDeleted):
		return ReasonConnectionDeleted, nil
	}
	return "", err
}
