package twofactor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staleLockStore counts attempts as the database queries do, but Credential
// always returns the lock that the first request read. Requests that run at
// the same time read the same lock in this way.
type staleLockStore struct {
	now         time.Time
	snapshot    Credential
	attempts    int
	lockedUntil *time.Time
}

func (s *staleLockStore) Credential(context.Context) (Credential, bool, error) {
	return s.snapshot, true, nil
}

func (s *staleLockStore) ReserveAttempt(context.Context) error {
	if s.attempts >= MaxAttempts {
		return ErrLocked
	}
	s.attempts++
	if s.attempts >= MaxAttempts {
		until := s.now.Add(LockoutDuration)
		s.lockedUntil = &until
	}
	return nil
}

func (s *staleLockStore) ResetAttempts(context.Context) error {
	s.attempts, s.lockedUntil = 0, nil
	return nil
}

func (s *staleLockStore) ClearEndedLock(_ context.Context, now time.Time) error {
	if s.lockedUntil == nil || s.lockedUntil.After(now) {
		return nil
	}
	s.attempts, s.lockedUntil = 0, nil
	return nil
}

func (s *staleLockStore) SetLastUsedStep(context.Context, int64) (int64, error) { return 0, nil }

func (s *staleLockStore) ConsumeBackupCode(context.Context, []byte) (bool, error) {
	return false, nil
}

func TestVerify_should_give_one_attempt_budget_to_requests_that_read_the_same_ended_lock(t *testing.T) {
	// Arrange
	cipher, err := NewCipher(testHexKey)
	require.NoError(t, err)
	now := time.Unix(1_700_000_000, 0)
	ended := now.Add(-time.Second)
	store := &staleLockStore{
		now:         now,
		snapshot:    Credential{Confirmed: true, Locked: true, LockedUntil: ended},
		attempts:    MaxAttempts,
		lockedUntil: &ended,
	}
	want := make([]error, 0, MaxAttempts+1)
	for range MaxAttempts {
		want = append(want, ErrBadCode)
	}
	want = append(want, ErrLocked)

	// Act
	got := make([]error, 0, MaxAttempts+1)
	for range MaxAttempts + 1 {
		// A code that is not six digits is wrong before the secret is read.
		_, err := Verify(context.Background(), cipher, store, "not-a-code", now, false)
		got = append(got, err)
	}

	// Assert
	assert.Equal(t, want, got)
}
