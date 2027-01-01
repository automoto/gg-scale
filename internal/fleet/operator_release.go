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

// The reasons of an operator release. The first four are states that this
// server cannot leave by itself: the backend set is read at start, a deleted
// connection has no credentials and is never restored, the mark of a start
// that did not use its connection is never removed, and the plugin column
// of a connection is never written after the create. The last two can end:
// an owner can save the connection again, and a cluster can answer again.
// So Release checks them again just before it releases, and for failing
// stops it first tries one more normal stop. A connection that is only
// unhealthy for a short time is none of them: the cleanup job keeps trying
// it.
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
	// ReasonConnectionFieldsChanged: after a plugin update, a stored key of
	// the connection has another type, or a required secret has no value,
	// so the plugin client sends no call with the connection, the stop
	// included. An owner who saves the connection again repairs it.
	ReasonConnectionFieldsChanged ReleaseReason = "connection_fields_changed"
	// ReasonStopsFailing: the cleanup job tried to stop the server at least
	// FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS times and the plugin failed
	// each time, and one more stop at the release failed too.
	ReasonStopsFailing ReleaseReason = "stops_failing"
	// ReasonStoppedNormally is no release: the stop that Release tries first
	// for failing stops worked, and the row ended as after a normal stop.
	ReasonStoppedNormally ReleaseReason = "stopped_normally"
)

// OperatorReleaseOptions are the limits of the operator release.
type OperatorReleaseOptions struct {
	// ReleaseAfterFailedStops is FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS.
	// Zero means 10.
	ReleaseAfterFailedStops int
	// CandidatesMax is FLEET_RELEASE_CANDIDATES_MAX: the largest number of
	// rows that List returns. Zero means 1000.
	CandidatesMax int
}

func (o OperatorReleaseOptions) failedStops() int {
	if o.ReleaseAfterFailedStops > 0 {
		return o.ReleaseAfterFailedStops
	}
	return 10
}

func (o OperatorReleaseOptions) candidatesMax() int {
	if o.CandidatesMax > 0 {
		return o.CandidatesMax
	}
	return 1000
}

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
	opts OperatorReleaseOptions
}

// NewOperatorRelease returns the operator release of m.
func NewOperatorRelease(pool *db.Pool, m *Manager, opts OperatorReleaseOptions) *OperatorRelease {
	return &OperatorRelease{pool: pool, m: m, opts: opts}
}

// Release marks the row released, after it checks that actor is an active
// platform admin (read again in the transaction) and that no backend of
// this server can stop the row. A row that a backend can stop is released
// only when the cleanup job counted at least ReleaseAfterFailedStops failed
// stops of it and one more normal stop, now, reaches the plugin and fails;
// when that stop works, the row ends as after a normal stop
// (ReasonStoppedNormally). Under the project lock, which a change of the
// connection takes too, the reason is read again before the release. It
// writes an audit row with the admin, the row, its backend, connection and
// reference, and logs the release.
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
	if reason == "" {
		if reason, err = r.tryStop(ctx, tenantID, id, a, actor); err != nil || reason == ReasonStoppedNormally {
			return reason, err
		}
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
		// A change of the connection takes the same project lock, so the
		// reason read again below stays until the commit.
		if err := q.LockProjectForAllocationCap(ctx, a.ProjectID); err != nil {
			return err
		}
		row, err := q.GetAllocationForOperatorRelease(ctx, int64(id))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.ReleasedAt.Valid {
			return ErrNotFound
		}
		if row.Backend != a.Backend || !slices.Equal(optional(row.ConnectionID), optional(a.ConnectionID)) {
			return fmt.Errorf("fleet: allocation %d changed; read it again", id)
		}
		if err := r.stillUnstoppable(ctx, a, reason, row.StopFailures); err != nil {
			return err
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

// tryStop is the rule for a row that a backend of this server can stop. With
// fewer than ReleaseAfterFailedStops failed job stops it is ErrHostCanStop.
// Else it runs one normal stop: a stop that works ends the row
// (ReasonStoppedNormally); a stop that did not reach the plugin (a busy
// connection, a start in progress, a local refusal) is returned as an error;
// only a stop that reached the plugin and failed or timed out gives
// ReasonStopsFailing. So the release never hides a server that this host can
// end with a normal stop.
func (r *OperatorRelease) tryStop(ctx context.Context, tenantID int64, id AllocationID, a *Allocation, actor projectadmin.Actor) (ReleaseReason, error) {
	var failures int32
	err := r.pool.Q(ctx, func(tx pgx.Tx) error {
		var err error
		failures, err = sqlcgen.New(tx).GetAllocationStopFailures(ctx, int64(id))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if int(failures) < r.opts.failedStops() {
		return "", ErrHostCanStop
	}
	hooked := WithCommitHook(db.WithoutTxCheck(ctx), func(ctx context.Context, tx pgx.Tx, id AllocationID) error {
		return actor.Audit(ctx, tx, tenantID, a.ProjectID, actionDeallocate, strconv.FormatInt(int64(id), 10), map[string]any{"by": "operator_release"})
	})
	stopErr := r.m.Deallocate(hooked, id)
	if stopErr == nil {
		slog.Info("fleet: the stop that a platform admin ran before a release worked; the row ended normally",
			"allocation_id", int64(id), "tenant_id", tenantID, "admin_user_id", actor.UserID)
		return ReasonStoppedNormally, nil
	}
	if !pluginStopFailed(ctx, stopErr) {
		return "", fmt.Errorf("fleet: operator release of allocation %d: the stop did not reach the plugin: %w", id, stopErr)
	}
	slog.Warn("fleet: the stop before a release failed again", "allocation_id", int64(id), "tenant_id", tenantID, "failed_stops", failures)
	return ReasonStopsFailing, nil
}

// pluginStopFailed reports a stop that reached the plugin and failed or
// timed out: not the end of the caller, a busy connection, a start in
// progress, a stop that this host refuses, or a connection that the plugin
// client does not send.
func pluginStopFailed(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if _, refused := StopRefusalText(err); refused {
		return false
	}
	for _, local := range []error{
		ErrConnectionBusy, ErrStartInProgress, ErrCredentialsNotOpened, ErrConfigNotOpened,
		ErrPluginNotAllowed, ErrPluginTooOld, ErrConnectionSecretMissing,
	} {
		if errors.Is(err, local) {
			return false
		}
	}
	return true
}

// stillUnstoppable reads the reason again under the project lock. For
// failing stops the count must still be reached; each other reason must
// still be the reason of the row.
func (r *OperatorRelease) stillUnstoppable(ctx context.Context, a *Allocation, reason ReleaseReason, failures int32) error {
	if reason == ReasonStopsFailing {
		if int(failures) < r.opts.failedStops() {
			return ErrHostCanStop
		}
		return nil
	}
	again, err := r.m.unstoppable(ctx, a)
	if err != nil {
		return err
	}
	if again != reason {
		return fmt.Errorf("fleet: allocation %d changed; read it again", a.ID)
	}
	return nil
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
	limit = min(max(limit, 1), r.opts.candidatesMax())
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
				DefaultBackends: defaults, ProjectBackends: projects,
				ReleaseAfterFailedStops: int32(r.opts.failedStops()), // #nosec G115 -- checked by the config, at most 1000
				RowLimit:                int32(limit - len(out)),     // #nosec G115 -- bounded
			})
			return err
		}); err != nil {
			return nil, fmt.Errorf("fleet: list release candidates of tenant %d: %w", tenant, err)
		}
		for _, row := range rows {
			out = append(out, ReleaseCandidate{
				ID: AllocationID(row.ID), TenantID: row.TenantID, ProjectID: row.ProjectID, Backend: row.Backend,
				BackendRef: row.BackendRef, Status: row.Status, ConnectionID: row.ConnectionID,
				RequestedAt: row.RequestedAt.Time, Reason: r.candidateReason(row, defaults, projects),
			})
		}
	}
	return out, nil
}

func (r *OperatorRelease) candidateReason(row sqlcgen.ListOperatorReleaseCandidatesRow, defaults, projects []string) ReleaseReason {
	loaded := projects
	if row.ConnectionID == nil {
		loaded = defaults
	}
	switch {
	case row.NotUsed:
		return ReasonConnectionNotUsed
	case row.ConnectionDeleted:
		return ReasonConnectionDeleted
	case !slices.Contains(loaded, row.Backend):
		return ReasonBackendNotLoaded
	case int(row.StopFailures) >= r.opts.failedStops():
		return ReasonStopsFailing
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
	t, err := m.stopTarget(ctx, a)
	switch {
	case err == nil:
		return fieldsReason(a, t)
	case errors.Is(err, ErrDefaultBackendNotRun), errors.Is(err, ErrProjectPluginNotServed):
		return ReasonBackendNotLoaded, nil
	case errors.Is(err, ErrConnectionPluginChanged):
		return ReasonConnectionPluginChanged, nil
	case errors.Is(err, ErrStopConnectionDeleted):
		return ReasonConnectionDeleted, nil
	}
	return "", err
}

// fieldsReason is ReasonConnectionFieldsChanged when the opened connection
// of t does not fit the field list of its plugin now (a stored key of
// another type, or a required secret with no value): the plugin client then
// sends no call with it. It logs the connection and the key, never a value.
func fieldsReason(a *Allocation, t target) (ReleaseReason, error) {
	if t.conn == nil {
		return "", nil
	}
	lister, ok := t.backend.(interface {
		ConnectionFields() ([]ConnectionField, error)
	})
	if !ok {
		return "", nil
	}
	fields, err := lister.ConnectionFields()
	if err != nil {
		return "", err
	}
	key, changed := ChangedFieldKey(fields, t.conn.Settings, t.conn.Secrets)
	if !changed {
		key, changed = MissingRequiredSecret(fields, t.conn.Secrets)
	}
	if !changed {
		return "", nil
	}
	slog.Warn("fleet: the connection of a server does not fit the field list of its plugin; an owner must save it again, or a platform admin may release the server",
		"allocation_id", int64(a.ID), "connection_id", t.conn.ID, "key", key)
	return ReasonConnectionFieldsChanged, nil
}
