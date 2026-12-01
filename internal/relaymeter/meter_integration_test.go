//go:build integration

package relaymeter

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/migrate"
	"github.com/automoto/gg-scale/internal/quota"
)

const (
	enforcedTenant   = int64(9301) // tier_0, enforce_quotas=true → allowance 1,000
	unenforcedTenant = int64(9302) // enforce_quotas=false → unmetered
)

type recorderMailer struct {
	mu   sync.Mutex
	msgs []mailer.Message
}

func (r *recorderMailer) Send(_ context.Context, msg mailer.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
	return nil
}

func (r *recorderMailer) subjects() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.msgs))
	for i, m := range r.msgs {
		out[i] = m.Subject
	}
	return out
}

func startMeterPostgres(t *testing.T) (*db.Pool, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx,
		"postgres:17",
		tcpostgres.WithDatabase("ggscale_test"),
		tcpostgres.WithUsername("ggscale"),
		tcpostgres.WithPassword("ggscale"),
		tcpostgres.BasicWaitStrategies(),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = ctr.Terminate(shutdownCtx)
	})

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	migrationsDir, err := filepath.Abs(filepath.Join("..", "..", "db", "migrations"))
	require.NoError(t, err)
	runner, err := migrate.New(dsn, migrationsDir)
	require.NoError(t, err)
	require.NoError(t, runner.Up())
	require.NoError(t, runner.Close())

	owner, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(owner.Close)
	_, err = owner.Exec(ctx, `
		INSERT INTO tenants (id, name, enforce_quotas) VALUES
			(9301, 'metered', true),
			(9302, 'unmetered', false);
		INSERT INTO control_panel_users (id, email, password_hash, email_verified_at)
		VALUES (9401, 'owner@example.com', '\x00'::bytea, now());
		INSERT INTO control_panel_memberships (control_panel_user_id, tenant_id, role)
		VALUES (9401, 9301, 'owner');
	`)
	require.NoError(t, err)

	appConfig, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	appConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE ggscale_app")
		return err
	}
	appRaw, err := pgxpool.NewWithConfig(ctx, appConfig)
	require.NoError(t, err)
	t.Cleanup(appRaw.Close)
	return db.NewPool(appRaw), owner
}

func newTestMeter(t *testing.T, at time.Time) (*Meter, *pgxpool.Pool, *recorderMailer) {
	t.Helper()
	pool, owner := startMeterPostgres(t)
	mails := &recorderMailer{}
	m := New(pool, mails, "noreply@ggscale.dev")
	m.now = func() time.Time { return at }
	return m, owner, mails
}

// seedUsage pre-loads the month's counter so threshold tests don't need a
// thousand increments.
func seedUsage(t *testing.T, owner *pgxpool.Pool, tenantID int64, month time.Time, sessions int64) {
	t.Helper()
	_, err := owner.Exec(context.Background(),
		`INSERT INTO relay_session_usage (tenant_id, month, sessions) VALUES ($1, $2, $3)`,
		tenantID, month, sessions)
	require.NoError(t, err)
}

// allow is Allow without the allocation cap, for tests that only check metering.
func allow(m *Meter, tenantID int64) error {
	_, err := m.Allow(context.Background(), tenantID)
	return err
}

func TestAllow_should_return_plan_alloc_cap_for_enforced_tenant(t *testing.T) {
	m, _, _ := newTestMeter(t, time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC))

	allocCap, err := m.Allow(context.Background(), enforcedTenant)

	require.NoError(t, err)
	assert.Equal(t, quota.LimitsForClass(0).RelayAllocationsPerNode, *allocCap)
}

func TestAllow_should_return_platform_admin_alloc_cap_override(t *testing.T) {
	for _, override := range []int64{5_000, 0, quota.Unlimited} {
		m, owner, _ := newTestMeter(t, time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC))
		_, err := owner.Exec(context.Background(),
			`INSERT INTO tenant_quota_overrides (tenant_id, axis, "limit") VALUES ($1, 'relay_allocations', $2)`,
			enforcedTenant, override)
		require.NoError(t, err)

		allocCap, err := m.Allow(context.Background(), enforcedTenant)

		require.NoError(t, err)
		assert.Equal(t, override, *allocCap)
	}
}

func TestAllow_should_return_no_alloc_cap_for_unenforced_tenant(t *testing.T) {
	m, _, _ := newTestMeter(t, time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC))

	allocCap, err := m.Allow(context.Background(), unenforcedTenant)

	require.NoError(t, err)
	assert.Nil(t, allocCap)
}

func TestAllow_unenforced_tenant_is_unmetered(t *testing.T) {
	m, _, mails := newTestMeter(t, time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC))

	for range 5 {
		require.NoError(t, allow(m, unenforcedTenant))
	}
	assert.Empty(t, mails.subjects())
}

func TestAllow_warns_once_at_80_percent(t *testing.T) {
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	m, owner, mails := newTestMeter(t, now)
	seedUsage(t, owner, enforcedTenant, monthStart(now), 799)

	require.NoError(t, allow(m, enforcedTenant)) // 800 = 80% of 1,000
	require.NoError(t, allow(m, enforcedTenant)) // 801: no second warning

	subjects := mails.subjects()
	require.Len(t, subjects, 1)
	assert.Contains(t, subjects[0], "80%")
}

func TestAllow_warns_at_100_percent_then_refuses(t *testing.T) {
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	m, owner, mails := newTestMeter(t, now)
	seedUsage(t, owner, enforcedTenant, monthStart(now), 999)

	require.NoError(t, allow(m, enforcedTenant)) // 1,000 = allowance

	err := allow(m, enforcedTenant) // 1,001 refused
	var qe *quota.ErrQuotaExceeded
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, quota.AxisRelaySessions, qe.Axis)
	assert.Equal(t, int64(1000), qe.Limit)

	// The refused attempt is not counted.
	var sessions int64
	require.NoError(t, owner.QueryRow(context.Background(),
		`SELECT sessions FROM relay_session_usage WHERE tenant_id = $1`, enforcedTenant).Scan(&sessions))
	assert.Equal(t, int64(1000), sessions)

	// Both thresholds were crossed by the same increment: 80% first (missed
	// earlier), then 100% — each warned exactly once.
	subjects := mails.subjects()
	require.Len(t, subjects, 2)
	assert.Contains(t, subjects[1], "allowance")
}

func TestAllow_zero_allowance_refuses_first_issuance_of_month(t *testing.T) {
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	m, owner, mails := newTestMeter(t, now)
	// A relay_sessions override of 0 must block all issuance — including the
	// very first one of an empty month, which the SQL upsert alone admits
	// (the allowance predicate only guards the conflict update).
	_, err := owner.Exec(context.Background(),
		`INSERT INTO tenant_quota_overrides (tenant_id, axis, "limit") VALUES ($1, 'relay_sessions', 0)`,
		enforcedTenant)
	require.NoError(t, err)

	err = allow(m, enforcedTenant)
	var qe *quota.ErrQuotaExceeded
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, quota.AxisRelaySessions, qe.Axis)
	assert.Equal(t, int64(0), qe.Limit)

	var months int
	require.NoError(t, owner.QueryRow(context.Background(),
		`SELECT count(*) FROM relay_session_usage WHERE tenant_id = $1`, enforcedTenant).Scan(&months))
	assert.Zero(t, months, "a refused attempt must not create the month row")
	assert.Empty(t, mails.subjects(), "a blocked tenant gets no 80%/100% warning mail")
}

func TestAllow_new_month_resets_the_allowance(t *testing.T) {
	july := time.Date(2026, 7, 31, 23, 0, 0, 0, time.UTC)
	m, owner, _ := newTestMeter(t, july)
	seedUsage(t, owner, enforcedTenant, monthStart(july), 1000)

	var qe *quota.ErrQuotaExceeded
	require.ErrorAs(t, allow(m, enforcedTenant), &qe, "july is exhausted")

	m.now = func() time.Time { return time.Date(2026, 8, 1, 0, 5, 0, 0, time.UTC) }
	assert.NoError(t, allow(m, enforcedTenant), "august starts fresh")
}

func TestAllow_unknown_tenant_errors(t *testing.T) {
	m, _, _ := newTestMeter(t, time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC))

	err := allow(m, 424242)
	require.Error(t, err)
	assert.False(t, errors.As(err, new(*quota.ErrQuotaExceeded)), "missing tenant is an internal error, not a quota rejection")
}

func TestMeter_Cap_should_return_the_cap_without_counting(t *testing.T) {
	at := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	m, owner, _ := newTestMeter(t, at)
	seedUsage(t, owner, enforcedTenant, monthStart(at), 7)

	allocCap, err := m.Cap(context.Background(), enforcedTenant)

	require.NoError(t, err)
	assert.Equal(t, quota.LimitsForClass(0).RelayAllocationsPerNode, *allocCap)
	var sessions int64
	require.NoError(t, owner.QueryRow(context.Background(),
		`SELECT sessions FROM relay_session_usage WHERE tenant_id = $1`, enforcedTenant).Scan(&sessions))
	assert.Equal(t, int64(7), sessions)
}
