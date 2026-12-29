package httpapi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestWSConnState_check_passes_while_verified(t *testing.T) {
	st := &wsConnState{lastVerified: time.Now(), tokenEnd: time.Now().Add(time.Hour)}
	assert.NoError(t, st.check(time.Minute))
}

func TestWSConnState_check_fails_once_marked_stale(t *testing.T) {
	st := &wsConnState{lastVerified: time.Now(), tokenEnd: time.Now().Add(time.Hour)}
	st.markStale(errRealtimeSessionRevoked)
	assert.ErrorIs(t, st.check(time.Minute), errRealtimeSessionRevoked)
}

func TestWSConnState_check_fails_closed_past_grace(t *testing.T) {
	// Sweeps failing (infrastructure) stop advancing lastVerified; the
	// bounded grace must close the connection rather than fail open forever.
	st := &wsConnState{lastVerified: time.Now().Add(-2 * time.Minute), tokenEnd: time.Now().Add(time.Hour)}
	assert.ErrorIs(t, st.check(time.Minute), errRealtimeUnverifiable)
}

func TestWSConnState_markVerified_never_revives_a_stale_connection(t *testing.T) {
	st := &wsConnState{lastVerified: time.Now().Add(-time.Hour)}
	st.markStale(errRealtimeSessionRevoked)
	st.markVerified(time.Now())
	assert.ErrorIs(t, st.check(time.Minute), errRealtimeSessionRevoked)
}

func TestWSConnState_check_fails_at_the_end_of_the_token(t *testing.T) {
	st := &wsConnState{lastVerified: time.Now(), tokenEnd: time.Now().Add(-time.Second)}

	assert.ErrorIs(t, st.check(time.Minute), errRealtimeTokenEnded)
}
