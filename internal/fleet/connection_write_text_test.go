package fleet_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// Each write error of a connection has a fixed sentence for a user and a
// status, also when a caller wrapped it. No text starts with "fleet: ".
func TestConnectionWriteText(t *testing.T) {
	tests := map[string]struct {
		err    error
		text   string
		status int
	}{
		"server can run": {fleet.ErrConnectionInUse,
			"A game server on this connection can still run. Stop it first.", http.StatusConflict},
		"fleet uses it": {fleet.ErrConnectionHasFleets,
			"A fleet uses this connection. Move or delete the fleet first.", http.StatusConflict},
		"limit": {fleet.ErrConnectionLimit,
			"This Game Project has the most backend connections that this server allows.", http.StatusConflict},
		"stale form": {fleet.ErrConnectionStale,
			"Someone changed this connection after you opened it. Open it again and repeat your change.", http.StatusConflict},
		"change during a start": {fleet.ErrConnectionChanged,
			"The backend connection of the fleet changed during the start. Try again.", http.StatusConflict},
		"busy": {fleet.ErrConnectionBusy,
			"The backend connection has too many calls in progress. Try again in a moment.", http.StatusServiceUnavailable},
		"test limit": {fleet.ErrConnectionTestLimit,
			"Too many connection tests. Wait a minute and try again.", http.StatusTooManyRequests},
		"test did not pass": {fleet.ErrConnectionTestFailed,
			"The connection test did not pass, so nothing was saved.", http.StatusUnprocessableEntity},
		"wrapped": {fmt.Errorf("fleet: update connection: %w", fleet.ErrConnectionInUse),
			"A game server on this connection can still run. Stop it first.", http.StatusConflict},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			text, status, ok := fleet.ConnectionWriteText(tt.err)

			assert.Equal(t, []any{tt.text, tt.status, true}, []any{text, status, ok})
		})
	}
}

func TestConnectionWriteText_should_not_know_another_error(t *testing.T) {
	_, _, ok := fleet.ConnectionWriteText(errors.New("fleet: some other error"))

	assert.False(t, ok)
}

func TestConnectionWriteText_should_give_no_text_with_the_package_prefix(t *testing.T) {
	var bad []string
	for _, err := range []error{
		fleet.ErrConnectionInUse, fleet.ErrConnectionHasFleets, fleet.ErrConnectionLimit, fleet.ErrConnectionStale,
		fleet.ErrConnectionChanged, fleet.ErrConnectionBusy, fleet.ErrConnectionTestLimit, fleet.ErrConnectionTestFailed,
	} {
		if text, _, _ := fleet.ConnectionWriteText(err); strings.HasPrefix(text, "fleet:") || text == "" {
			bad = append(bad, err.Error())
		}
	}

	assert.Empty(t, bad)
}

// A stale form version stays an ErrConnectionChanged for the callers that
// check that error.
func TestErrConnectionStale_should_be_a_connection_change(t *testing.T) {
	assert.ErrorIs(t, fleet.ErrConnectionStale, fleet.ErrConnectionChanged)
}
