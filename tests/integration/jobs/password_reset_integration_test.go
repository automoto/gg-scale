//go:build integration

package jobs_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/jobs"
	"github.com/automoto/gg-scale/internal/mailer"
)

func TestSendPasswordResetEmail_delivers_for_known_account_only(t *testing.T) {
	pool, raw := startJobsDB(t)
	ctx := context.Background()
	rec := &mailer.Recorder{}
	deps := jobs.PasswordResetDeps{
		Pool: pool, Mailer: rec, MailFrom: "no-reply@example.test",
		BaseURL: "http://app.example.test",
	}

	_, err := raw.Exec(ctx, `
INSERT INTO player_accounts (email, password_hash, email_verified_at)
VALUES ('known@example.test', '\x00'::bytea, now())`)
	require.NoError(t, err)

	// Unknown address: silent no-op, no email, no token row.
	require.NoError(t, jobs.SendPasswordResetEmail(ctx, deps,
		jobs.PasswordResetSurfacePlayerAccount, "unknown@example.test"))
	assert.Empty(t, rec.Snapshot())

	// Known address: token row + email carrying the reset link.
	require.NoError(t, jobs.SendPasswordResetEmail(ctx, deps,
		jobs.PasswordResetSurfacePlayerAccount, "known@example.test"))
	sent := rec.Snapshot()
	require.Len(t, sent, 1)
	assert.True(t, strings.Contains(sent[0].Body, "/v1/players/account/reset-password?token="),
		"email must carry the reset link: %q", sent[0].Body)
	var tokens int64
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT count(*) FROM player_account_password_resets`).Scan(&tokens))
	assert.Equal(t, int64(1), tokens)
}

func TestSweepExpiredPasswordResets_removes_only_long_expired_rows(t *testing.T) {
	pool, raw := startJobsDB(t)
	ctx := context.Background()

	_, err := raw.Exec(ctx, `
INSERT INTO player_accounts (id, email, password_hash)
VALUES ('11111111-1111-1111-1111-111111111111', 'sweep@example.test', '\x00'::bytea);
INSERT INTO control_panel_users (id, email, password_hash)
VALUES (9101, 'sweep-cp@example.test', '\x00'::bytea);
INSERT INTO player_account_password_resets (player_account_id, token_hash, expires_at)
VALUES
    ('11111111-1111-1111-1111-111111111111', '\x01'::bytea, now() - interval '2 days'),
    ('11111111-1111-1111-1111-111111111111', '\x02'::bytea, now() + interval '1 hour');
INSERT INTO control_panel_password_resets (control_panel_user_id, token_hash, expires_at)
VALUES
    (9101, '\x03'::bytea, now() - interval '2 days'),
    (9101, '\x04'::bytea, now() + interval '1 hour')`)
	require.NoError(t, err)

	require.NoError(t, jobs.SweepExpiredPasswordResets(ctx, pool))

	var players, controlPanel int64
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT count(*) FROM player_account_password_resets`).Scan(&players))
	require.NoError(t, raw.QueryRow(ctx,
		`SELECT count(*) FROM control_panel_password_resets`).Scan(&controlPanel))
	assert.Equal(t, int64(1), players, "only the long-expired player token is swept")
	assert.Equal(t, int64(1), controlPanel, "only the long-expired dashboard token is swept")
}

// The lookup ignores letter case, so the email goes to the address stored on
// the account, not to the text that was typed.
func TestSendPasswordResetEmail_should_send_to_the_stored_address(t *testing.T) {
	cases := map[string]struct{ surface, insert string }{
		"control panel": {jobs.PasswordResetSurfaceControlPanel,
			`INSERT INTO control_panel_users (email, password_hash, email_verified_at) VALUES ('Stored@Example.test', '\x00'::bytea, now())`},
		"player account": {jobs.PasswordResetSurfacePlayerAccount,
			`INSERT INTO player_accounts (email, password_hash, email_verified_at) VALUES ('Stored@Example.test', '\x00'::bytea, now())`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			pool, raw := startJobsDB(t)
			ctx := context.Background()
			rec := &mailer.Recorder{}
			deps := jobs.PasswordResetDeps{Pool: pool, Mailer: rec, MailFrom: "no-reply@example.test", BaseURL: "http://app.example.test"}
			_, err := raw.Exec(ctx, c.insert)
			require.NoError(t, err)

			require.NoError(t, jobs.SendPasswordResetEmail(ctx, deps, c.surface, "stored@example.test"))

			sent := rec.Snapshot()
			require.Len(t, sent, 1)
			assert.Equal(t, []string{"Stored@Example.test"}, sent[0].To)
		})
	}
}

type failingMailer struct{ err error }

func (m failingMailer) Send(context.Context, mailer.Message) error { return m.err }

// River runs a job again after an error, and each run mails one more link.
func TestPasswordResetEmailWorker_should_not_try_again_when_the_mail_can_be_delivered(t *testing.T) {
	pool, raw := startJobsDB(t)
	_, err := raw.Exec(t.Context(), `INSERT INTO player_accounts (email, password_hash, email_verified_at) VALUES ('known@example.test', '\x00', now())`)
	require.NoError(t, err)
	refused := errors.New("451 try again later")
	work := func(sendErr error) error {
		w := jobs.NewPasswordResetEmailWorker(jobs.PasswordResetDeps{Pool: pool, Mailer: failingMailer{sendErr}, MailFrom: "no-reply@example.test"})
		return w.Work(t.Context(), &river.Job[jobs.PasswordResetEmailArgs]{
			Args: jobs.PasswordResetEmailArgs{Surface: jobs.PasswordResetSurfacePlayerAccount, Email: "known@example.test"}})
	}

	assert.NoError(t, work(mailer.ErrDeliveryUnknown))
	assert.ErrorIs(t, work(refused), refused)
}

// The number of jobs from one request each minute, for a day.
func TestPasswordResetInsertOpts_one_day_of_requests_has_a_limit(t *testing.T) {
	for name, tc := range map[string]struct {
		interval time.Duration
		want     int
	}{
		"15 minutes": {15 * time.Minute, 96},
		"no limit":   {0, 1440},
	} {
		t.Run(name, func(t *testing.T) {
			_, raw := startJobsDB(t)
			client, err := river.NewClient(riverpgxv5.New(raw), &river.Config{})
			require.NoError(t, err)
			start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

			added := 0
			for minute := range 1440 {
				opts := river.InsertOpts{}
				if limit := jobs.PasswordResetInsertOpts(tc.interval); limit != nil {
					opts = *limit
				}
				opts.ScheduledAt = start.Add(time.Duration(minute) * time.Minute)
				res, err := client.Insert(t.Context(),
					jobs.PasswordResetEmailArgs{Surface: jobs.PasswordResetSurfaceControlPanel, Email: "a@example.test"}, &opts)
				require.NoError(t, err)
				if !res.UniqueSkippedAsDuplicate {
					added++
				}
			}

			assert.Equal(t, tc.want, added)
		})
	}
}
