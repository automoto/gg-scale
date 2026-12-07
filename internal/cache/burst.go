package cache

import "time"

// BurstRefillWindow is how long a slot must sit at/below its sustained cap to
// refill the full burst budget. Draining above sustained is proportional to how
// far above (full-2× load drains 1:1); refilling is linear over this window.
const BurstRefillWindow = time.Hour

// BurstSlotState is the state behind the PostgreSQL grant allocator: live
// usage, remaining burst budget, and last assessment time.
type BurstSlotState struct {
	Count          int64
	BurstRemaining time.Duration
	LastAssessed   time.Time
	Sustained      int64
	BurstBudget    time.Duration
}

// AssessBurst charges or refills the elapsed interval at the current live
// count. While the count is above sustained the budget drains by
// elapsed × (count−sustained)/sustained, so camping at 2× sustained drains 1:1.
// At/below sustained it refills at BurstBudget/BurstRefillWindow up to
// BurstBudget. The model parameters are persisted with the slot so releases
// and heartbeats can account for time without their callers repeating them.
func AssessBurst(st *BurstSlotState, now time.Time) {
	if st.LastAssessed.IsZero() || st.BurstBudget <= 0 {
		return
	}
	elapsed := now.Sub(st.LastAssessed)
	if elapsed <= 0 {
		return
	}
	if st.Sustained > 0 && st.Count > st.Sustained {
		drain := time.Duration(float64(elapsed) * float64(st.Count-st.Sustained) / float64(st.Sustained))
		st.BurstRemaining = max(0, st.BurstRemaining-drain)
	} else {
		refill := time.Duration(float64(elapsed) * float64(st.BurstBudget) / float64(BurstRefillWindow))
		st.BurstRemaining = min(st.BurstBudget, st.BurstRemaining+refill)
	}
	st.LastAssessed = now
}
