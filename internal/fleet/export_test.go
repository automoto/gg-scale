package fleet

import "time"

var ValidateBackendForTest = validateBackend

var (
	EncodeFleetConfigForTest = encodeFleetConfig
	FleetRowToModelForTest   = fleetRowToModel
)

var (
	ConnectionADForTest    = connectionAD
	SealCredentialsForTest = sealCredentials
	OpenCredentialsForTest = openCredentials

	ConnectionRowToModelForTest = connectionRowToModel

	CheckConnectionValuesForTest = checkConnectionValues
	MergeConnectionValuesForTest = mergeConnectionValues
	LockedFieldChangedForTest    = lockedFieldChanged
	HealthClassForTest           = healthClass
	CheckRecheckedForTest        = checkRechecked
	CheckConnectionConfigForTest = checkConnectionConfig
)

// LimiterEntriesForTest is the number of connections that the call limiter
// of m keeps an entry for.
func LimiterEntriesForTest(m *Manager) int {
	m.limiter.mu.Lock()
	defer m.limiter.mu.Unlock()
	return len(m.limiter.slots)
}

// LimitAllowsForTest runs one test of project 1 at each time of at and
// returns the answer of each.
func LimitAllowsForTest(maxPerMinute int, at []time.Time) []bool {
	i := 0
	l := newTestLimiter(maxPerMinute, func() time.Time { return at[i] })
	out := make([]bool, len(at))
	for i = range at {
		out[i] = l.allow(1)
	}
	return out
}
