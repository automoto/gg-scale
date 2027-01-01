package fleet

import (
	"context"
	"testing"
	"time"
)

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
	CheckClearSecretsForTest     = checkClearSecrets
	ShownSettingsForTest         = shownSettings
	CheckRecheckedForTest        = checkRechecked
	CheckConnectionConfigForTest = checkConnectionConfig
	ConnectionNameErrorForTest   = connectionNameError
)

// UnstoppableForTest is why no backend of m can stop a, or "".
func UnstoppableForTest(ctx context.Context, m *Manager, a *Allocation) (ReleaseReason, error) {
	return m.unstoppable(ctx, a)
}

// LimiterEntriesForTest is the number of connections that the call limiter
// of m keeps an entry for.
func LimiterEntriesForTest(m *Manager) int {
	m.limiter.mu.Lock()
	defer m.limiter.mu.Unlock()
	return len(m.limiter.slots)
}

// HoldConnectionSlotForTest takes a call slot of connection id on m and
// returns the function that gives it back.
func HoldConnectionSlotForTest(t *testing.T, m *Manager, id int64) func() {
	t.Helper()
	release, err := m.limiter.acquire(t.Context(), id)
	if err != nil {
		t.Fatalf("hold a slot: %v", err)
	}
	return release
}

// RunTestForTest runs the connection test of a with its limit and timeout.
func RunTestForTest(ctx context.Context, a *ConnectionAdmin, cb ConnectionBackend, c *Connection) (TestResult, error) {
	return a.runTest(ctx, cb, c, a.opts.TestTimeout)
}

// ForgetForTest runs the forget call of a.
func ForgetForTest(ctx context.Context, a *ConnectionAdmin, cb ConnectionBackend, id int64) {
	a.forget(ctx, cb, id)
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

// CheckAddressForTest reports whether the host accepts addr as the address
// of a game server.
func CheckAddressForTest(addr string) bool { return checkAddress(addr) == nil }
