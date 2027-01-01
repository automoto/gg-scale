//go:build integration

package jobs_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/jobs"
)

func startJobsDB(t *testing.T) (*db.Pool, *pgxpool.Pool) {
	t.Helper()
	raw, err := pgxpool.New(context.Background(), jobsPostgres.Database(t))
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	return db.NewPool(raw), raw
}

func TestSweepExpiredTrustedDevices_removes_only_expired_rows(t *testing.T) {
	pool, raw := startJobsDB(t)
	ctx := context.Background()

	var userID int64
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO control_panel_users (email, password_hash, email_verified_at)
		 VALUES ('gc@example.com', '\x00', now()) RETURNING id`).Scan(&userID))
	var accountID string
	require.NoError(t, raw.QueryRow(ctx,
		`INSERT INTO player_accounts (email, password_hash, email_verified_at)
		 VALUES ('gc-player@example.com', '\x00', now()) RETURNING id`).Scan(&accountID))

	_, err := raw.Exec(ctx,
		`INSERT INTO control_panel_trusted_devices (control_panel_user_id, token_hash, expires_at)
		 VALUES ($1, '\x01', now() - interval '1 day'),
		        ($1, '\x02', now() + interval '1 day')`, userID)
	require.NoError(t, err)
	_, err = raw.Exec(ctx,
		`INSERT INTO player_account_trusted_devices (player_account_id, token_hash, expires_at)
		 VALUES ($1, '\x03', now() - interval '1 day'),
		        ($1, '\x04', now() + interval '1 day')`, accountID)
	require.NoError(t, err)

	require.NoError(t, jobs.SweepExpiredTrustedDevices(ctx, pool))

	var controlPanelLeft, playersLeft int64
	require.NoError(t, raw.QueryRow(ctx, `SELECT count(*) FROM control_panel_trusted_devices`).Scan(&controlPanelLeft))
	require.NoError(t, raw.QueryRow(ctx, `SELECT count(*) FROM player_account_trusted_devices`).Scan(&playersLeft))
	assert.Equal(t, int64(1), controlPanelLeft, "only the live control panel device survives")
	assert.Equal(t, int64(1), playersLeft, "only the live player device survives")
}
