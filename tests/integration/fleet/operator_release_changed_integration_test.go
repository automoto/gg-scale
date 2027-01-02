//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// A change of the row or of its connection while the release waits for the
// project lock gives ErrAllocationChanged, which the page shows as 409.
func TestOperatorRelease_should_give_a_fixed_error_when_the_row_changes_during_the_release(t *testing.T) {
	cases := map[string]struct {
		arrange func(t *testing.T, w releaseWorld) int64
		change  string
	}{
		"backend of the row": {
			arrange: func(t *testing.T, w releaseWorld) int64 { return w.rowOf(t, "plugin:old", nil, "ready", `{}`) },
			change:  `UPDATE game_server_allocations SET backend = 'plugin:other' WHERE id = $1`,
		},
		"reason of the row": {
			arrange: func(t *testing.T, w releaseWorld) int64 {
				c := w.create(t, "own")
				w.asOwner(t, `UPDATE fleet_connections SET deleted_at = now() WHERE id = $1`, c.ID)
				return w.rowOf(t, "plugin:example", &c.ID, "ready", `{}`)
			},
			change: `UPDATE fleet_connections SET deleted_at = NULL
			         WHERE id = (SELECT connection_id FROM game_server_allocations WHERE id = $1)`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			w := startReleaseWorld(t)
			id := tc.arrange(t, w)
			lock := w.holdLock(t)
			errs := make(chan error, 1)
			go func() {
				_, err := w.release.Release(w.ctx(), w.tenantA, fleet.AllocationID(id), w.operator)
				errs <- err
			}()
			w.waitForLockWaits(t, 1)
			_, err := lock.Exec(context.Background(), tc.change, id)
			require.NoError(t, err)

			// Act
			require.NoError(t, lock.Commit(context.Background()))
			err = <-errs

			// Assert
			_, status, ok := fleet.ReleaseErrorText(err)
			assert.Equal(t, []any{true, http.StatusConflict, true, false},
				[]any{errors.Is(err, fleet.ErrAllocationChanged), status, ok, w.released(t, id)})
		})
	}
}
