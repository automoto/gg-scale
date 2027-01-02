//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
)

// releaseWorld is an admin world with a platform admin and the operator
// release of its manager. The manager runs no platform default and the
// project plugin "example".
type releaseWorld struct {
	adminWorld
	release  *fleet.OperatorRelease
	operator projectadmin.Actor
}

func startReleaseWorld(t *testing.T) releaseWorld {
	t.Helper()
	w := startAdminWorld(t, 5)
	var adminID int64
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`INSERT INTO control_panel_users (email, email_verified_at, is_platform_admin) VALUES ('operator@example.test', now(), true) RETURNING id`).Scan(&adminID))
	return releaseWorld{adminWorld: w, release: fleet.NewOperatorRelease(w.app, w.mgr, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 3, CandidatesMax: 1000}), operator: projectadmin.Actor{UserID: adminID}}
}

// rowOf stores an unreleased row of the backend, on the connection or on the
// platform default, with a deleted fleet.
func (w releaseWorld) rowOf(t *testing.T, backend string, connID *int64, status, metadata string) int64 {
	t.Helper()
	ctx := context.Background()
	var fleetID, id int64
	require.NoError(t, w.owner.QueryRow(ctx,
		`INSERT INTO fleets (tenant_id, project_id, name, backend, connection_id, deleted_at)
		 VALUES ($1, $2, 'row-fleet-' || nextval('fleets_id_seq'), $3, $4, now()) RETURNING id`,
		w.tenantA, w.a1, backend, connID).Scan(&fleetID))
	require.NoError(t, w.owner.QueryRow(ctx,
		`INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status, connection_id, metadata)
		 VALUES ($1, $2, $3, $4, 'ref-1', $5::allocation_status, $6, $7::jsonb) RETURNING id`,
		w.tenantA, w.a1, fleetID, backend, status, connID, metadata).Scan(&id))
	return id
}

func (w releaseWorld) released(t *testing.T, id int64) bool {
	t.Helper()
	var released bool
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT released_at IS NOT NULL FROM game_server_allocations WHERE id = $1`, id).Scan(&released))
	return released
}

func (w releaseWorld) ctx() context.Context { return db.WithTenant(context.Background(), w.tenantA) }

const notUsedMeta = `{"ggscale.dev/connection-not-used":"true"}`

func TestOperatorRelease_should_refuse_a_caller_that_is_not_a_platform_admin(t *testing.T) {
	cases := map[string]func(t *testing.T, w releaseWorld) projectadmin.Actor{
		"tenant owner": func(_ *testing.T, w releaseWorld) projectadmin.Actor { return w.actor },
		"token of a platform admin": func(_ *testing.T, w releaseWorld) projectadmin.Actor {
			return projectadmin.Actor{UserID: w.operator.UserID, TokenID: 5, TokenCreatorID: w.operator.UserID}
		},
		"token with no user": func(*testing.T, releaseWorld) projectadmin.Actor { return projectadmin.Actor{TokenID: 5} },
		"disabled platform admin": func(t *testing.T, w releaseWorld) projectadmin.Actor {
			w.asOwner(t, `UPDATE control_panel_users SET disabled_at = now() WHERE id = $1`, w.operator.UserID)
			return w.operator
		},
	}
	for name, actor := range cases {
		t.Run(name, func(t *testing.T) {
			w := startReleaseWorld(t)
			id := w.rowOf(t, "plugin:old", nil, "ready", `{}`)

			_, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), actor(t, w))

			assert.Equal(t, []bool{true, false}, []bool{errors.Is(err, fleet.ErrNotPlatformAdmin), w.released(t, id)})
		})
	}
}

// A caller that is not a platform admin gets the same answer for a row that
// exists and for one that does not, so it cannot learn the allocation ids of
// another tenant.
func TestOperatorRelease_should_give_a_non_admin_the_same_answer_for_any_row(t *testing.T) {
	w := startReleaseWorld(t)
	id := w.rowOf(t, "plugin:old", nil, "ready", `{}`)

	_, existing := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.actor)
	_, missing := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id+100000), w.actor)

	assert.Equal(t, []bool{true, true}, []bool{errors.Is(existing, fleet.ErrNotPlatformAdmin), errors.Is(missing, fleet.ErrNotPlatformAdmin)})
}

// The admin must use the normal stop for a server that this host can end, so
// the release never hides a server that still runs.
func TestOperatorRelease_should_refuse_a_row_that_this_server_can_stop(t *testing.T) {
	w := startReleaseWorld(t)
	c := w.create(t, "own")
	id := w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)

	_, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	assert.Equal(t, []bool{true, false}, []bool{errors.Is(err, fleet.ErrHostCanStop), w.released(t, id)})
}

func TestOperatorRelease_should_release_a_row_that_no_backend_of_this_server_can_stop(t *testing.T) {
	cases := map[string]struct {
		arrange func(t *testing.T, w releaseWorld) int64
		want    fleet.ReleaseReason
	}{
		// This manager runs no platform default: as after FLEET_BACKEND was
		// changed or emptied.
		"platform default backend not run": {
			arrange: func(t *testing.T, w releaseWorld) int64 { return w.rowOf(t, "plugin:old", nil, "ready", `{}`) },
			want:    fleet.ReasonBackendNotLoaded,
		},
		"plugin left FLEET_PROJECT_PLUGINS": {
			arrange: func(t *testing.T, w releaseWorld) int64 {
				c := w.create(t, "own")
				w.asOwner(t, `UPDATE fleet_connections SET plugin = 'gone' WHERE id = $1`, c.ID)
				return w.rowOf(t, "plugin:gone", &c.ID, "ready", `{}`)
			},
			want: fleet.ReasonBackendNotLoaded,
		},
		"start that did not use the connection": {
			arrange: func(t *testing.T, w releaseWorld) int64 {
				c := w.create(t, "own")
				return w.rowOf(t, "plugin:example", &c.ID, "failed", notUsedMeta)
			},
			want: fleet.ReasonConnectionNotUsed,
		},
		"connection deleted": {
			arrange: func(t *testing.T, w releaseWorld) int64 {
				c := w.create(t, "own")
				w.asOwner(t, `UPDATE fleet_connections SET deleted_at = now(), credentials = '{}', version = version + 1 WHERE id = $1`, c.ID)
				return w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
			},
			want: fleet.ReasonConnectionDeleted,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := startReleaseWorld(t)
			id := tc.arrange(t, w)

			reason, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

			require.NoError(t, err)
			assert.Equal(t, []any{tc.want, true}, []any{reason, w.released(t, id)})
		})
	}
}

// The row counts for the live limit and blocks the delete of its connection
// until the release; after it, the project is below the limit and the
// connection can be deleted.
func TestOperatorRelease_should_free_the_limit_and_the_delete_of_the_connection(t *testing.T) {
	// Arrange
	w := startReleaseWorld(t)
	c := w.create(t, "own")
	id := w.rowOf(t, "plugin:example", &c.ID, "failed", notUsedMeta)
	var fleetID int64
	require.NoError(t, w.owner.QueryRow(context.Background(), `SELECT fleet_id FROM game_server_allocations WHERE id = $1`, id).Scan(&fleetID))
	start := func() error {
		_, _, err := w.store.InsertPending(w.ctx(), fleet.AllocationRequest{TenantID: w.tenantA, ProjectID: w.a1, FleetID: fleetID, Region: "local", MaxLive: 1}, "plugin:example", nil)
		return err
	}
	limitBefore := start()
	deleteBefore := w.admin.DeleteConnection(context.Background(), w.tenantA, w.a1, c.ID, w.actor)

	// Act
	_, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	// Assert
	require.NoError(t, err)
	assert.Equal(t,
		[]bool{true, true, true, true},
		[]bool{errors.Is(limitBefore, fleet.ErrLiveAllocationLimit), errors.Is(deleteBefore, fleet.ErrConnectionInUse),
			start() == nil, w.admin.DeleteConnection(context.Background(), w.tenantA, w.a1, c.ID, w.actor) == nil})
}

func TestOperatorRelease_should_write_an_audit_row(t *testing.T) {
	w := startReleaseWorld(t)
	c := w.create(t, "own")
	id := w.rowOf(t, "plugin:example", &c.ID, "failed", notUsedMeta)

	_, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	require.NoError(t, err)
	var payload string
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT payload::text FROM platform_audit_log WHERE action = 'fleet.allocation.operator_release' AND actor_user_id = $1 AND target = $2`,
		w.operator.UserID, itoa(id)).Scan(&payload))
	assert.True(t, containsAll(payload, `"backend": "plugin:example"`, `"backend_ref": "ref-1"`, `"connection_id": `+itoa(c.ID), `"reason": "connection_not_used"`), payload)
}

// The admin view lists the rows that this server may not stop, and not a row
// that it can stop.
func TestOperatorRelease_List_should_show_the_rows_that_this_server_cannot_stop(t *testing.T) {
	w := startReleaseWorld(t)
	c := w.create(t, "own")
	stoppable := w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
	old := w.rowOf(t, "plugin:old", nil, "ready", `{}`)
	notUsed := w.rowOf(t, "plugin:example", &c.ID, "failed", notUsedMeta)

	rows, _, err := w.release.List(context.Background(), w.operator, 100)

	require.NoError(t, err)
	got := map[int64]fleet.ReleaseReason{}
	for _, r := range rows {
		got[int64(r.ID)] = r.Reason
	}
	assert.Equal(t, map[int64]fleet.ReleaseReason{old: fleet.ReasonBackendNotLoaded, notUsed: fleet.ReasonConnectionNotUsed}, got, "row %d must not be listed", stoppable)
}

// failingRow stores a live row on a connection whose plugin fails each
// stop, with the count of failed job stops.
func (w releaseWorld) failingRow(t *testing.T, failures int) int64 {
	t.Helper()
	c := w.create(t, "failing-"+strconv.Itoa(failures))
	w.asOwner(t, `UPDATE fleet_connections SET settings = '{"api_url": "https://203.0.113.10/fail/plugin"}' WHERE id = $1`, c.ID)
	id := w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
	w.asOwner(t, `UPDATE game_server_allocations SET stop_failures = $2, stop_failed_at = now() WHERE id = $1`, id, failures)
	return id
}

func (w releaseWorld) stopCalls(t *testing.T) int {
	t.Helper()
	n := 0
	for _, c := range w.calls(t) {
		if c.Call == "deallocate" {
			n++
		}
	}
	return n
}

// After the set number of failed job stops, and one more stop at the release
// that fails too, a platform admin may release the row.
func TestOperatorRelease_should_release_a_row_whose_stops_keep_failing(t *testing.T) {
	w := startReleaseWorld(t)
	id := w.failingRow(t, 3)

	reason, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	require.NoError(t, err)
	assert.Equal(t, []any{fleet.ReasonStopsFailing, true, 1}, []any{reason, w.released(t, id), w.stopCalls(t)})
}

func TestOperatorRelease_should_refuse_a_row_with_fewer_failed_stops_than_the_limit(t *testing.T) {
	w := startReleaseWorld(t)
	id := w.failingRow(t, 2)

	_, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	assert.Equal(t, []any{true, false, 0}, []any{errors.Is(err, fleet.ErrHostCanStop), w.released(t, id), w.stopCalls(t)})
}

// A cluster that answers again ends the server with a normal stop: the
// release never hides a server that this host can end.
func TestOperatorRelease_should_end_the_row_normally_when_the_last_stop_works(t *testing.T) {
	w := startReleaseWorld(t)
	c := w.create(t, "back")
	id := w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
	w.asOwner(t, `UPDATE game_server_allocations SET stop_failures = 3 WHERE id = $1`, id)

	reason, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	require.NoError(t, err)
	var releases int
	require.NoError(t, w.owner.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log WHERE action = 'fleet.allocation.operator_release' AND target = $1`, itoa(id)).Scan(&releases))
	assert.Equal(t, []any{fleet.ReasonStoppedNormally, true, 1, 0}, []any{reason, w.released(t, id), w.stopCalls(t), releases})
}

// A stop that does not reach the plugin (here: a start that still runs) never
// allows a release, also after the set number of failed stops.
func TestOperatorRelease_should_refuse_when_the_last_stop_does_not_reach_the_plugin(t *testing.T) {
	w := startReleaseWorld(t)
	c := w.create(t, "starting")
	id := w.rowOf(t, "plugin:example", &c.ID, "pending", `{}`)
	w.asOwner(t, `UPDATE game_server_allocations SET backend_ref = '', requested_at = now(), stop_failures = 3 WHERE id = $1`, id)

	_, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	assert.Equal(t, []any{true, false, 0}, []any{errors.Is(err, fleet.ErrStartInProgress), w.released(t, id), w.stopCalls(t)})
}

func TestOperatorRelease_List_should_show_a_row_whose_stops_keep_failing(t *testing.T) {
	w := startReleaseWorld(t)
	failing := w.failingRow(t, 3)
	fewer := w.failingRow(t, 2)

	rows, _, err := w.release.List(context.Background(), w.operator, 100)

	require.NoError(t, err)
	got := map[int64]fleet.ReleaseReason{}
	for _, r := range rows {
		got[int64(r.ID)] = r.Reason
	}
	assert.Equal(t, map[int64]fleet.ReleaseReason{failing: fleet.ReasonStopsFailing}, got, "row %d must not be listed", fewer)
}

// upgradedRow stores a live row on a connection whose stored values no
// longer fit the field list of the plugin, as after a plugin update that
// made the token a plain value: the token is in the settings, and the
// credentials have no token.
func (w releaseWorld) upgradedRow(t *testing.T) (*fleet.Connection, int64) {
	t.Helper()
	c := w.create(t, "upgraded")
	id := w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
	w.asOwner(t, `UPDATE fleet_connections SET settings = settings || '{"token": "tok-MOVEDMARKER-31c2"}', credentials = '{}' WHERE id = $1`, c.ID)
	return c, id
}

// The plugin client sends no call with such a connection, the stop
// included. The row is a release candidate with its own reason.
func TestOperatorRelease_should_release_a_row_whose_connection_no_longer_fits_the_plugin(t *testing.T) {
	w := startReleaseWorld(t)
	_, id := w.upgradedRow(t)
	stopErr := w.mgr.Deallocate(w.ctx(), fleet.AllocationID(id))

	reason, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	require.NoError(t, err)
	assert.Equal(t, []any{true, fleet.ReasonConnectionFieldsChanged, true}, []any{stopErr != nil, reason, w.released(t, id)})
}

// An owner who saves the connection again repairs it: the normal stop works,
// and the release refuses the row again.
func TestOperatorRelease_should_refuse_a_row_whose_connection_was_saved_again(t *testing.T) {
	w := startReleaseWorld(t)
	c, id := w.upgradedRow(t)
	stuck := w.mgr.Deallocate(w.ctx(), fleet.AllocationID(id))
	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version,
		fleet.ConnectionChange{Secrets: fleet.Secrets{"token": exampleToken}}, w.actor)
	require.NoError(t, err)

	_, releaseErr := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)
	stopErr := w.mgr.Deallocate(w.ctx(), fleet.AllocationID(id))

	assert.Equal(t, []any{true, true, nil, true}, []any{stuck != nil, errors.Is(releaseErr, fleet.ErrHostCanStop), stopErr, w.released(t, id)})
}

func TestOperatorRelease_List_should_refuse_a_caller_that_is_not_a_platform_admin(t *testing.T) {
	w := startReleaseWorld(t)

	_, _, err := w.release.List(context.Background(), w.actor, 100)

	assert.ErrorIs(t, err, fleet.ErrNotPlatformAdmin)
}
