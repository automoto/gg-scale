package fleet_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// Each error of the operator release has a fixed sentence for the admin and
// a status, also when it is wrapped.
func TestReleaseErrorText(t *testing.T) {
	tests := map[string]struct {
		err    error
		text   string
		status int
	}{
		"not an admin": {fleet.ErrNotPlatformAdmin,
			"Only a platform admin can release a server that this server cannot stop.", http.StatusForbidden},
		"host can stop": {fleet.ErrHostCanStop,
			"This server can stop this game server. Use the normal stop.", http.StatusConflict},
		"changed": {fmt.Errorf("fleet: operator release of allocation 7: %w", fleet.ErrAllocationChanged),
			"This game server changed after you opened the page. Open the page again and repeat the release.", http.StatusConflict},
		"not found": {fleet.ErrNotFound,
			"This game server is not there, or it already ended.", http.StatusNotFound},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			text, status, ok := fleet.ReleaseErrorText(tt.err)

			assert.Equal(t, []any{tt.text, tt.status, true}, []any{text, status, ok})
		})
	}
}

func TestReleaseErrorText_should_not_know_another_error(t *testing.T) {
	_, _, ok := fleet.ReleaseErrorText(errors.New("fleet: some other error"))

	assert.False(t, ok)
}
