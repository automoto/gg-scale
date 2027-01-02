//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// A live row on a connection whose stored values no longer fit the field
// list of the plugin can be released (ReasonConnectionFieldsChanged), so the
// admin view must show it, also before the job counted failed stops.
func TestOperatorRelease_List_should_show_a_row_whose_connection_no_longer_fits_the_plugin(t *testing.T) {
	w := startReleaseWorld(t)
	_, id := w.upgradedRow(t)

	rows, _, err := w.release.List(context.Background(), w.operator, 100)

	require.NoError(t, err)
	got := map[int64]fleet.ReleaseReason{}
	for _, r := range rows {
		got[int64(r.ID)] = r.Reason
	}
	assert.Equal(t, fleet.ReasonConnectionFieldsChanged, got[id])
}

// Each row of the list gives its count of failed stops, from both sources of
// the list: the SQL filter and a connection that does not fit.
func TestOperatorRelease_List_should_give_the_failed_stops_of_each_row(t *testing.T) {
	w := startReleaseWorld(t)
	old := w.rowOf(t, "plugin:old", nil, "ready", `{}`)
	_, unfit := w.upgradedRow(t)
	w.asOwner(t, `UPDATE game_server_allocations SET stop_failures = 2 WHERE id = $1`, old)
	w.asOwner(t, `UPDATE game_server_allocations SET stop_failures = 1 WHERE id = $1`, unfit)

	rows, _, err := w.release.List(context.Background(), w.operator, 100)

	require.NoError(t, err)
	got := map[int64]int32{}
	for _, r := range rows {
		got[int64(r.ID)] = r.StopFailures
	}
	assert.Equal(t, map[int64]int32{old: 2, unfit: 1}, got)
}

// The rows of a connection that does not fit count for the limit of the
// list together with the rows of the SQL filter, in id order.
func TestOperatorRelease_List_should_keep_the_limit_with_the_rows_of_a_connection_that_does_not_fit(t *testing.T) {
	w := startReleaseWorld(t)
	old := w.rowOf(t, "plugin:old", nil, "ready", `{}`)
	c, first := w.upgradedRow(t)
	w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)

	rows, _, err := w.release.List(context.Background(), w.operator, 2)

	require.NoError(t, err)
	var ids []int64
	for _, r := range rows {
		ids = append(ids, int64(r.ID))
	}
	assert.Equal(t, []int64{old, first}, ids)
}

// releaseWithFieldsDown is the operator release of a manager whose project
// plugin cannot give its field list now, as during a restart.
func (w releaseWorld) releaseWithFieldsDown() *fleet.OperatorRelease {
	opts := w.opts
	opts.ProjectBackends = map[string]fleet.Backend{"plugin:example": fieldsDown{w.opts.ProjectBackends["plugin:example"]}}
	mgr := fleet.NewManager(w.store, fleet.NewPostgresFleetStore(w.app, nil), nil, opts)
	return fleet.NewOperatorRelease(w.app, mgr, fleet.OperatorReleaseOptions{ReleaseAfterFailedStops: 3, CandidatesMax: 1000})
}

// A plugin whose field list is down says nothing about its connections: the
// list skips them and still shows the other candidates, and the release of a
// row on such a connection is refused, never done.
func TestOperatorRelease_should_not_release_or_fail_the_list_while_a_field_list_is_down(t *testing.T) {
	w := startReleaseWorld(t)
	old := w.rowOf(t, "plugin:old", nil, "ready", `{}`)
	c := w.create(t, "own")
	onConn := w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
	release := w.releaseWithFieldsDown()

	rows, _, listErr := release.List(context.Background(), w.operator, 100)
	_, releaseErr := release.Release(w.ctx(), w.tenantA, fleet.AllocationID(onConn), w.operator)

	var ids []int64
	for _, r := range rows {
		ids = append(ids, int64(r.ID))
	}
	assert.Equal(t, []any{nil, []int64{old}, true, false}, []any{listErr, ids, releaseErr != nil, w.released(t, onConn)})
}

// An owner who saves the connection again passed a test, so the failed
// stops that the job counted start again from 0, and the release needs a
// new count.
func TestOperatorRelease_should_need_a_new_count_after_the_owner_saved_the_connection(t *testing.T) {
	w := startReleaseWorld(t)
	c := w.create(t, "saved")
	id := w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
	w.asOwner(t, `UPDATE game_server_allocations SET stop_failures = 3, stop_failed_at = now() WHERE id = $1`, id)
	name := "saved-again"
	_, _, err := w.admin.UpdateConnection(context.Background(), w.tenantA, w.a1, c.ID, c.Version, fleet.ConnectionChange{Name: &name}, w.actor)
	require.NoError(t, err)

	_, releaseErr := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)

	var failures int
	require.NoError(t, w.owner.QueryRow(context.Background(), `SELECT stop_failures FROM game_server_allocations WHERE id = $1`, id).Scan(&failures))
	assert.Equal(t, []any{0, true, false}, []any{failures, errors.Is(releaseErr, fleet.ErrHostCanStop), w.released(t, id)})
}
