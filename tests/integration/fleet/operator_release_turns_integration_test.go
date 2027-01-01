//go:build integration

package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// rowIn stores an unreleased row of a backend that this server does not run
// in the project of the tenant, with a deleted fleet.
func (w releaseWorld) rowIn(t *testing.T, tenant, project int64) int64 {
	t.Helper()
	ctx := context.Background()
	var fleetID, id int64
	require.NoError(t, w.owner.QueryRow(ctx,
		`INSERT INTO fleets (tenant_id, project_id, name, backend, deleted_at)
		 VALUES ($1, $2, 'row-fleet-' || nextval('fleets_id_seq'), 'plugin:old', now()) RETURNING id`,
		tenant, project).Scan(&fleetID))
	require.NoError(t, w.owner.QueryRow(ctx,
		`INSERT INTO game_server_allocations (tenant_id, project_id, fleet_id, backend, backend_ref, status)
		 VALUES ($1, $2, $3, 'plugin:old', 'ref-1', 'ready') RETURNING id`,
		tenant, project, fleetID).Scan(&id))
	return id
}

func candidateIDs(rows []fleet.ReleaseCandidate) []int64 {
	ids := []int64{}
	for _, r := range rows {
		ids = append(ids, int64(r.ID))
	}
	return ids
}

// One tenant cannot fill the list: it takes one row from each tenant in
// turn, the oldest first, and says that the list was cut.
func TestOperatorRelease_List_should_take_the_rows_of_the_tenants_in_turn(t *testing.T) {
	w := startReleaseWorld(t)
	a1 := w.rowIn(t, w.tenantA, w.a1)
	w.rowIn(t, w.tenantA, w.a2)
	b1 := w.rowIn(t, w.tenantB, w.b1)

	rows, cut, err := w.release.List(context.Background(), w.operator, 2)

	require.NoError(t, err)
	assert.Equal(t, []any{[]int64{a1, b1}, true}, []any{candidateIDs(rows), cut})
}

func TestOperatorRelease_List_should_not_say_cut_when_every_row_is_listed(t *testing.T) {
	w := startReleaseWorld(t)
	a1 := w.rowIn(t, w.tenantA, w.a1)
	a2 := w.rowIn(t, w.tenantA, w.a2)
	b1 := w.rowIn(t, w.tenantB, w.b1)

	rows, cut, err := w.release.List(context.Background(), w.operator, 3)

	require.NoError(t, err)
	assert.Equal(t, []any{[]int64{a1, b1, a2}, false}, []any{candidateIDs(rows), cut})
}
