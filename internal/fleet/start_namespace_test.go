package fleet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
)

// requestRecorder records each start request that reaches the backend.
type requestRecorder struct {
	*fakeBackend
	reqs []fleet.AllocationRequest
}

func (b *requestRecorder) Allocate(ctx context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	b.reqs = append(b.reqs, req)
	return b.fakeBackend.Allocate(ctx, conn, req)
}

func agonesFleetRow(t *testing.T, cfg map[string]string, connID *int64) sqlcgen.Fleet {
	t.Helper()
	raw, err := fleet.EncodeFleetConfigForTest(nil, 2, 1, fleet.AgonesBackend, cfg)
	require.NoError(t, err)
	return sqlcgen.Fleet{ID: 1, ProjectID: 2, Backend: fleet.AgonesBackend, Config: raw, ConnectionID: connID}
}

func TestAllocate_should_record_the_namespace_of_the_start_on_the_row_only(t *testing.T) {
	// Arrange
	store := newFakeStore()
	backend := &requestRecorder{fakeBackend: &fakeBackend{name: fleet.AgonesBackend, allocateImpl: func(int) (*fleet.Allocation, error) {
		return &fleet.Allocation{BackendRef: "games-x/gs-1", Address: "10.0.0.1:7777", Status: fleet.StatusReady}, nil
	}}}
	fleets := rowFleetStore{row: agonesFleetRow(t, map[string]string{"fleet_name": "gs", "namespace": "games-x"}, nil)}
	mgr := fleet.NewManager(store, fleets, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})

	// Act
	got, err := mgr.Allocate(t.Context(), sampleReq())

	// Assert
	require.NoError(t, err)
	require.Len(t, backend.reqs, 1)
	_, inLabels := backend.reqs[0].Labels[fleet.StartNamespaceKey]
	assert.Equal(t, []any{"games-x", false}, []any{store.allocations[got.ID].Metadata[fleet.StartNamespaceKey], inLabels})
}

func TestRowMetadata(t *testing.T) {
	cases := []struct {
		name    string
		backend string
		config  map[string]string
		labels  map[string]string
		want    map[string]string
	}{
		{"should_record_the_namespace_of_a_plain_config", fleet.AgonesBackend, map[string]string{"namespace": "games-x"}, map[string]string{fleet.ResolutionLabel: "mm_1"},
			map[string]string{fleet.ResolutionLabel: "mm_1", fleet.StartNamespaceKey: "games-x"}},
		{"should_record_an_empty_namespace_for_a_plain_config_without_one", fleet.AgonesBackend, map[string]string{"fleet_name": "gs"}, map[string]string{fleet.ResolutionLabel: "mm_1"},
			map[string]string{fleet.ResolutionLabel: "mm_1", fleet.StartNamespaceKey: ""}},
		{"should_record_nothing_for_a_secret_backend", "plugin:x", map[string]string{"namespace": "games-x"}, map[string]string{fleet.ResolutionLabel: "mm_1"},
			map[string]string{fleet.ResolutionLabel: "mm_1"}},
		{"should_not_take_the_key_from_the_request_labels", fleet.AgonesBackend, nil, map[string]string{fleet.ResolutionLabel: "mm_1", fleet.StartNamespaceKey: "other"},
			map[string]string{fleet.ResolutionLabel: "mm_1", fleet.StartNamespaceKey: ""}},
		{"should_drop_the_key_of_the_request_labels_for_a_secret_backend", "plugin:x", nil, map[string]string{fleet.ResolutionLabel: "mm_1", fleet.StartNamespaceKey: "other"},
			map[string]string{fleet.ResolutionLabel: "mm_1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			req := fleet.AllocationRequest{Backend: tc.backend, Config: tc.config, Labels: tc.labels}

			// Act
			got := fleet.RowMetadataForTest(req)

			// Assert
			assert.Equal(t, tc.want, got)
		})
	}
}

// A platform default server whose start answer was lost is stopped by its
// label after the fleet changed. The label search goes to the namespace of
// the start, not to the namespace that the fleet has now.
func TestManagerDeallocate_should_search_the_namespace_of_the_start(t *testing.T) {
	cases := []struct {
		name  string
		start map[string]string
		now   sqlcgen.Fleet
		// earlier: the row was written by an earlier release, with no key.
		earlier bool
		want    map[string]string
	}{
		{"should_use_the_start_namespace_after_a_move_to_a_connection", map[string]string{"fleet_name": "gs", "namespace": "games-x"},
			agonesFleetRow(t, map[string]string{"fleet_name": "gs"}, ptr(int64(7))), false, map[string]string{"fleet_name": "gs", "namespace": "games-x"}},
		{"should_use_the_start_namespace_after_an_edit_of_the_namespace", map[string]string{"fleet_name": "gs", "namespace": "games-x"},
			agonesFleetRow(t, map[string]string{"fleet_name": "gs", "namespace": "games-y"}, nil), false, map[string]string{"fleet_name": "gs", "namespace": "games-x"}},
		{"should_search_the_default_namespace_after_an_edit_from_no_namespace", map[string]string{"fleet_name": "gs"},
			agonesFleetRow(t, map[string]string{"fleet_name": "gs", "namespace": "games-y"}, nil), false, map[string]string{"fleet_name": "gs"}},
		{"should_use_the_fleet_config_for_a_row_of_an_earlier_release", map[string]string{"fleet_name": "gs"},
			agonesFleetRow(t, map[string]string{"fleet_name": "gs", "namespace": "games-y"}, nil), true, map[string]string{"fleet_name": "gs", "namespace": "games-y"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			store := newFakeStore()
			backend := &configCleaner{fakeBackend: &fakeBackend{name: fleet.AgonesBackend}}
			mgr := fleet.NewManager(store, rowFleetStore{row: tc.now}, backend, fleet.ManagerOptions{Clock: zeroClock, Grants: &fakeGrants{}})
			req := sampleReq()
			req.Backend = fleet.AgonesBackend
			req.Config = tc.start
			req.Labels = map[string]string{fleet.ResolutionLabel: "mm_lost"}
			id, _, err := store.InsertPending(t.Context(), req, backend.name, nil)
			require.NoError(t, err)
			store.allocations[id].RequestedAt = staleStart
			if tc.earlier {
				delete(store.allocations[id].Metadata, fleet.StartNamespaceKey)
			}

			// Act
			err = mgr.Deallocate(t.Context(), id)

			// Assert
			assert.Equal(t, []any{nil, fleet.StatusShutdown, []map[string]string{tc.want}},
				[]any{err, store.allocations[id].Status, backend.configs})
		})
	}
}
