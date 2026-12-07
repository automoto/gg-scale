package cache_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/cache"
)

func TestAssessBurst_charges_or_refills_the_elapsed_interval(t *testing.T) {
	const (
		sustained = 100
		budget    = 10 * time.Minute
	)
	tests := []struct {
		name      string
		count     int64
		remaining time.Duration
		elapsed   time.Duration
		want      time.Duration
	}{
		{"drains 1:1 at twice sustained", 200, budget, 4 * time.Minute, 6 * time.Minute},
		{"drains at half rate halfway above sustained", 150, budget, 4 * time.Minute, 8 * time.Minute},
		{"drain clamps at zero", 200, budget, 20 * time.Minute, 0},
		{"refills fully over one window below sustained", 50, 0, cache.BurstRefillWindow, budget},
		{"refills linearly over part of the window", 50, 0, cache.BurstRefillWindow / 2, budget / 2},
		{"refills at exactly sustained", sustained, 0, cache.BurstRefillWindow / 2, budget / 2},
		{"refill clamps at the budget", 50, 9 * time.Minute, cache.BurstRefillWindow, budget},
		{"no elapsed time changes nothing", 200, budget, 0, budget},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Unix(1_700_000_000, 0)
			st := cache.BurstSlotState{
				Count:          tc.count,
				BurstRemaining: tc.remaining,
				LastAssessed:   t0,
				Sustained:      sustained,
				BurstBudget:    budget,
			}

			cache.AssessBurst(&st, t0.Add(tc.elapsed))

			assert.Equal(t, tc.want, st.BurstRemaining)
		})
	}
}

func TestAssessBurst_advances_the_assessment_time(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	st := cache.BurstSlotState{Count: 200, BurstRemaining: time.Minute, LastAssessed: t0, Sustained: 100, BurstBudget: 10 * time.Minute}

	cache.AssessBurst(&st, t0.Add(time.Minute))

	assert.Equal(t, t0.Add(time.Minute), st.LastAssessed)
}

func TestAssessBurst_charges_each_interval_at_the_count_held_during_it(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	st := cache.BurstSlotState{Count: 200, BurstRemaining: 10 * time.Minute, LastAssessed: t0, Sustained: 100, BurstBudget: 10 * time.Minute}

	// 5 minutes at 2× drains 5 minutes; the count then drops to sustained and
	// the next half window refills 5 minutes.
	cache.AssessBurst(&st, t0.Add(5*time.Minute))
	afterDrain := st.BurstRemaining
	st.Count = 100
	cache.AssessBurst(&st, t0.Add(5*time.Minute+cache.BurstRefillWindow/2))

	assert.Equal(t, 5*time.Minute, afterDrain)
	assert.Equal(t, 10*time.Minute, st.BurstRemaining)
}

func TestAssessBurst_ignores_a_state_that_was_never_assessed(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	tests := []struct {
		name string
		st   cache.BurstSlotState
	}{
		{"zero LastAssessed", cache.BurstSlotState{Count: 200, BurstRemaining: time.Minute, Sustained: 100, BurstBudget: 10 * time.Minute}},
		{"zero BurstBudget", cache.BurstSlotState{Count: 200, BurstRemaining: time.Minute, LastAssessed: now.Add(-time.Hour), Sustained: 100}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := tc.st

			cache.AssessBurst(&st, now)

			assert.Equal(t, tc.st, st)
		})
	}
}
