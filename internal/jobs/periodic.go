package jobs

import (
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/automoto/gg-scale/internal/relaynode"
)

// PeriodicRegistration pairs a periodic job's args with its recurrence
// interval.
type PeriodicRegistration struct {
	Args     river.JobArgs
	Interval time.Duration
}

// InsertOpts lets one run of a kind be open at a time and ends a run after
// three tries: the next interval adds a new one. Without it the runs of a job
// that keeps failing pile up and hold the workers. Nil means that the job
// brings its own options.
func (r PeriodicRegistration) InsertOpts() *river.InsertOpts {
	if _, ok := r.Args.(river.JobArgsWithInsertOpts); ok {
		return nil
	}
	return &river.InsertOpts{MaxAttempts: 3, UniqueOpts: oneOpenRun()}
}

// oneOpenRun refuses a new run of a kind while an earlier one is not done.
func oneOpenRun() river.UniqueOpts {
	return river.UniqueOpts{ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable,
		rivertype.JobStateRunning, rivertype.JobStateScheduled,
	}}
}

// PeriodicRegistrations is the single source of truth for the periodic
// maintenance schedule; the server also runs each job once at startup.
// River does not persist periodic schedules — interval timers reset on every
// process start — so an interval longer than the typical deploy cadence
// degrades to run-on-start only. Keep intervals at or below the TTL of the
// rows a job reaps.
func PeriodicRegistrations() []PeriodicRegistration {
	return []PeriodicRegistration{
		{Args: GameSessionGCArgs{}, Interval: time.Hour},
		{Args: TrustedDeviceGCArgs{}, Interval: 24 * time.Hour},
		{Args: ConnectionGrantGCArgs{}, Interval: time.Hour},
		{Args: MatchmakerGCArgs{}, Interval: time.Hour},
		// Short interval: a server that no player uses costs money.
		{Args: FleetCleanupArgs{}, Interval: 2 * time.Minute},
		{Args: StorageWarnArgs{}, Interval: time.Hour},
		{Args: PasswordResetGCArgs{}, Interval: 24 * time.Hour},
		{Args: SignInGCArgs{}, Interval: time.Hour},
		{Args: PlayerDeletePurgeArgs{}, Interval: time.Hour},
		{Args: RealtimeTicketGCArgs{}, Interval: time.Hour},
		{Args: TenantSignupExpiryArgs{}, Interval: time.Hour},
		// Short interval: a period reset should land within minutes of its
		// calendar boundary, and the sweep is one indexed query per tenant
		// when nothing is due.
		{Args: LeaderboardPeriodResetArgs{}, Interval: 5 * time.Minute},
		// Registered relay nodes stop being advertised within a few probes of
		// failing or draining, so this must stay short.
		{Args: RelayNodeProbeArgs{}, Interval: relaynode.ProbeInterval},
	}
}
