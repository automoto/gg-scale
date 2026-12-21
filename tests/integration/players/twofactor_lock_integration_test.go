//go:build integration

package players_test

import (
	"context"
	"net/url"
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

func TestClearEndedPlayerAccountTOTPLock(t *testing.T) {
	pool, raw := startPlayersDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	ended, future := now.Add(-time.Hour), now.Add(time.Hour)
	const atCap = int32(twofactor.MaxAttempts)
	tests := []struct {
		name        string
		attempts    int32
		lockedUntil *time.Time
		// otherAccount runs the query for an account that does not own the row.
		otherAccount bool
		want         totpLock
	}{
		{name: "should_clear_a_lock_that_has_ended", attempts: atCap, lockedUntil: &ended},
		{name: "should_clear_a_lock_that_ends_now", attempts: atCap, lockedUntil: &now},
		{name: "should_keep_a_lock_that_has_not_ended", attempts: atCap, lockedUntil: &future, want: totpLock{atCap, future.Unix()}},
		{name: "should_keep_a_row_with_no_lock", attempts: atCap - 1, want: totpLock{Attempts: atCap - 1}},
		{name: "should_keep_the_ended_lock_of_another_account", attempts: atCap, lockedUntil: &ended, otherAccount: true, want: totpLock{atCap, ended.Unix()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			email := tt.name + "@example.com"
			createVerifiedAccount(t, raw, email)
			var accountID pgtype.UUID
			require.NoError(t, raw.QueryRow(ctx,
				`INSERT INTO player_account_totp (player_account_id, secret_enc, confirmed_at, attempts, locked_until)
				 SELECT id, '\x00', now(), $2::int, $3::timestamptz FROM player_accounts WHERE email = $1
				 RETURNING player_account_id`, email, tt.attempts, tt.lockedUntil).Scan(&accountID))
			target := accountID
			if tt.otherAccount {
				// The nil UUID is the id of no account.
				target = pgtype.UUID{Valid: true}
			}

			// Act
			err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
				return sqlcgen.New(tx).ClearEndedPlayerAccountTOTPLock(ctx, sqlcgen.ClearEndedPlayerAccountTOTPLockParams{
					PlayerAccountID: target,
					Now:             pgtype.Timestamptz{Time: now, Valid: true},
				})
			})
			require.NoError(t, err)

			// Assert
			var got totpLock
			require.NoError(t, raw.QueryRow(ctx,
				`SELECT attempts, COALESCE(extract(epoch FROM locked_until), 0)::bigint
				 FROM player_account_totp WHERE player_account_id = $1`, accountID).Scan(&got.Attempts, &got.LockedUntil))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPlayerAccountTwoFactor_should_accept_a_valid_code_after_the_lock_ends(t *testing.T) {
	// Arrange
	s := startSSOSite(t)
	const email = "lock-ended@example.com"
	createVerifiedAccount(t, s.raw, email)
	secret := s.seedTOTP(t, email, true)
	_, err := s.raw.Exec(context.Background(),
		`UPDATE player_account_totp SET attempts = $2, locked_until = now() - interval '1 second'
		 WHERE player_account_id = (SELECT id FROM player_accounts WHERE email = $1)`, email, twofactor.MaxAttempts)
	require.NoError(t, err)
	c := newBrowser(t)
	csrf := primeCSRF(t, c, s.url)
	resp, body := tfPostForm(t, c, s.url+accountBasePath+"/login", loginForm(email, csrf))
	require.Equal(t, accountChallengePath, resp.Header.Get("Location"), body)

	// Act
	resp, _ = tfPostForm(t, c, s.url+accountChallengePath, url.Values{"_csrf": {csrf}, "code": {totpNow(t, secret)}})

	// Assert
	assert.Equal(t, accountBasePath+"/", resp.Header.Get("Location"))
}
