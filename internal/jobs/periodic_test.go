package jobs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/gamesession"
	"github.com/automoto/gg-scale/internal/verifycode"
)

func intervalFor(t *testing.T, kind string) time.Duration {
	t.Helper()
	for _, r := range PeriodicRegistrations() {
		if r.Args.Kind() == kind {
			return r.Interval
		}
	}
	t.Fatalf("no periodic registration for kind %q", kind)
	return 0
}

func TestPeriodicRegistrations_game_session_gc_runs_hourly(t *testing.T) {
	assert.Equal(t, time.Hour, intervalFor(t, GameSessionGCKind))
}

// Sessions expire after gamesession.DefaultTTL; the GC must recur at least
// that often or expired rows pile up between deploys.
func TestPeriodicRegistrations_game_session_gc_keeps_pace_with_session_ttl(t *testing.T) {
	assert.LessOrEqual(t, intervalFor(t, GameSessionGCKind), gamesession.DefaultTTL)
}

// An expired approval holds its tenant name until this job runs, so the job
// must recur more often than the code lifetime.
func TestPeriodicRegistrations_tenant_signup_expiry_keeps_pace_with_invite_ttl(t *testing.T) {
	assert.Less(t, intervalFor(t, TenantSignupExpiryKind), verifycode.InviteTTL)
}

func TestPeriodicRegistrations_relay_node_probe_runs_every_ten_seconds(t *testing.T) {
	assert.Equal(t, 10*time.Second, intervalFor(t, RelayNodeProbeKind))
}

func TestPeriodicRegistration_should_keep_the_options_of_a_job_that_has_its_own(t *testing.T) {
	assert.Nil(t, PeriodicRegistration{Args: RelayNodeProbeArgs{}}.InsertOpts())
}

func TestRelayNodeProbeArgs_should_not_retry(t *testing.T) {
	assert.Equal(t, 1, RelayNodeProbeArgs{}.InsertOpts().MaxAttempts)
}

func TestRelayNodeProbeArgs_should_use_its_own_queue(t *testing.T) {
	assert.Equal(t, RelayNodeProbeQueue, RelayNodeProbeArgs{}.InsertOpts().Queue)
}

func TestRelayNodeProbeWorker_should_time_out_within_one_interval(t *testing.T) {
	w := NewRelayNodeProbeWorker(nil)

	assert.Equal(t, 10*time.Second, w.Timeout(nil))
}

func TestPeriodicRegistrations_player_delete_purge_runs_hourly(t *testing.T) {
	assert.Equal(t, time.Hour, intervalFor(t, PlayerDeletePurgeKind))
}

func TestPeriodicRegistrations_all_jobs_registered_with_positive_interval(t *testing.T) {
	kinds := make(map[string]bool)
	for _, r := range PeriodicRegistrations() {
		kinds[r.Args.Kind()] = true
		assert.Positive(t, r.Interval, "kind %s", r.Args.Kind())
	}
	for _, want := range []string{
		GameSessionGCKind, TrustedDeviceGCKind, ConnectionGrantGCKind,
		MatchmakerGCKind, StorageWarnKind, PlayerDeletePurgeKind, RealtimeTicketGCKind,
		RelayNodeProbeKind,
	} {
		assert.True(t, kinds[want], "missing periodic registration for %s", want)
	}
}
