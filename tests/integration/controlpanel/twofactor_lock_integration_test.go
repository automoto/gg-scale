//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// totpLock is the attempt counter of one two-factor row and the end of its
// lock in Unix seconds, 0 for no lock.
type totpLock struct {
	Attempts    int32
	LockedUntil int64
}

func TestClearEndedControlPanelTOTPLock(t *testing.T) {
	pool, raw := startTwoFactorDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	ended, future := now.Add(-time.Hour), now.Add(time.Hour)
	const atCap = int32(twofactor.MaxAttempts)
	tests := []struct {
		name        string
		attempts    int32
		lockedUntil *time.Time
		// otherUser runs the query for a user that does not own the row.
		otherUser bool
		want      totpLock
	}{
		{name: "should_clear_a_lock_that_has_ended", attempts: atCap, lockedUntil: &ended},
		{name: "should_clear_a_lock_that_ends_now", attempts: atCap, lockedUntil: &now},
		{name: "should_keep_a_lock_that_has_not_ended", attempts: atCap, lockedUntil: &future, want: totpLock{atCap, future.Unix()}},
		{name: "should_keep_a_row_with_no_lock", attempts: atCap - 1, want: totpLock{Attempts: atCap - 1}},
		{name: "should_keep_the_ended_lock_of_another_user", attempts: atCap, lockedUntil: &ended, otherUser: true, want: totpLock{atCap, ended.Unix()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			userID := createVerifiedUser(t, raw, tt.name+"@example.com")
			_, err := raw.Exec(ctx,
				`INSERT INTO control_panel_user_totp (control_panel_user_id, secret_enc, confirmed_at, attempts, locked_until)
				 VALUES ($1, '\x00', now(), $2, $3)`, userID, tt.attempts, tt.lockedUntil)
			require.NoError(t, err)
			target := userID
			if tt.otherUser {
				target = createVerifiedUser(t, raw, "other-"+tt.name+"@example.com")
			}

			// Act
			err = pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
				return sqlcgen.New(tx).ClearEndedControlPanelTOTPLock(ctx, sqlcgen.ClearEndedControlPanelTOTPLockParams{
					ControlPanelUserID: target,
					Now:                pgtype.Timestamptz{Time: now, Valid: true},
				})
			})
			require.NoError(t, err)

			// Assert
			var got totpLock
			require.NoError(t, raw.QueryRow(ctx,
				`SELECT attempts, COALESCE(extract(epoch FROM locked_until), 0)::bigint
				 FROM control_panel_user_totp WHERE control_panel_user_id = $1`, userID).Scan(&got.Attempts, &got.LockedUntil))
			assert.Equal(t, tt.want, got)
		})
	}
}
