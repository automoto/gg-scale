// Package relaymeter meters managed-relay credential issuances against the
// class RelaySessionsPerMonth allowance. It
// follows the platform quota policy: warn the tenant's admins at 80% and
// 100%, then refuse only NEW credential issuance — in-flight TURN sessions
// are never dropped, and the counter resets each calendar month. Tenants
// without enforce_quotas are counted but never refused (zero-config
// self-host stays unmetered).
package relaymeter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/quota"
)

// Meter counts relay credential issuances per tenant per calendar month and
// enforces the class allowance for quota-enforced tenants.
type Meter struct {
	pool     *db.Pool
	mailer   mailer.Mailer
	mailFrom string
	now      func() time.Time
}

// New builds a Meter. mailer may be nil (warnings are then log-only).
func New(pool *db.Pool, m mailer.Mailer, mailFrom string) *Meter {
	return &Meter{pool: pool, mailer: m, mailFrom: mailFrom, now: time.Now}
}

// Allow counts one credential issuance for the tenant and reports whether it
// may proceed. Past the allowance it returns *quota.ErrQuotaExceeded (the
// refused attempt is not counted). The count, the allowance check, and the
// warn-claim updates run in one tenant-context transaction; warning emails go
// out after commit, best-effort.
//
// allocCap is the tenant's effective RelayAllocationsPerNode for the
// credential: the platform-admin override when set, else the class value. It
// is nil for a tenant without enforce_quotas, which leaves the relay's own
// default.
func (m *Meter) Allow(ctx context.Context, tenantID int64) (allocCap *int64, err error) {
	month := monthStart(m.now())
	var warn80, warn100 bool
	var allowance, sessions int64

	tctx := db.WithTenant(ctx, tenantID)
	err = m.pool.Q(tctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		qc, err := q.GetTenantQuotaContext(tctx)
		if err != nil {
			return fmt.Errorf("relay meter: quota context: %w", err)
		}
		allowance, allocCap, err = limitsFor(qc)
		if err != nil {
			return err
		}
		// A zero allowance blocks all issuance. Refuse before the upsert:
		// its allowance predicate only guards the conflict update, so the
		// first insert of an empty month would slip through (and fire both
		// warning thresholds).
		if allowance == 0 {
			return &quota.ErrQuotaExceeded{Axis: quota.AxisRelaySessions, Limit: 0, Current: 0}
		}

		sessions, err = q.IncrementRelaySessions(tctx, sqlcgen.IncrementRelaySessionsParams{
			Month:     pgtype.Date{Time: month, Valid: true},
			Allowance: allowance,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return &quota.ErrQuotaExceeded{Axis: quota.AxisRelaySessions, Limit: allowance, Current: allowance}
		}
		if err != nil {
			return fmt.Errorf("relay meter: increment: %w", err)
		}
		if allowance == quota.Unlimited {
			return nil
		}

		monthArg := pgtype.Date{Time: month, Valid: true}
		if crossed80(sessions, allowance) {
			n, err := q.MarkRelayUsageWarned80(tctx, monthArg)
			if err != nil {
				return fmt.Errorf("relay meter: mark 80%%: %w", err)
			}
			warn80 = n > 0
		}
		if crossed100(sessions, allowance) {
			n, err := q.MarkRelayUsageWarned100(tctx, monthArg)
			if err != nil {
				return fmt.Errorf("relay meter: mark 100%%: %w", err)
			}
			warn100 = n > 0
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if warn80 {
		m.sendWarning(ctx, tenantID, warn80Email(sessions, allowance))
	}
	if warn100 {
		m.sendWarning(ctx, tenantID, warn100Email(allowance))
	}
	return allocCap, nil
}

// Cap returns the allocation cap Allow would return, without counting a
// session or checking the allowance. A move off a draining relay uses it: the
// session already exists, so it must not use the allowance again.
func (m *Meter) Cap(ctx context.Context, tenantID int64) (*int64, error) {
	var allocCap *int64
	tctx := db.WithTenant(ctx, tenantID)
	err := m.pool.Q(tctx, func(tx pgx.Tx) error {
		qc, err := sqlcgen.New(tx).GetTenantQuotaContext(tctx)
		if err != nil {
			return fmt.Errorf("relay meter: quota context: %w", err)
		}
		_, allocCap, err = limitsFor(qc)
		return err
	})
	return allocCap, err
}

// limitsFor resolves the monthly allowance and the allocation cap. The cap is
// nil for a tenant without enforce_quotas.
func limitsFor(qc sqlcgen.GetTenantQuotaContextRow) (allowance int64, allocCap *int64, err error) {
	if !qc.EnforceQuotas {
		return quota.Unlimited, nil, nil
	}
	limits, err := quota.ResolveSnapshot(int(qc.Tier), qc.Overrides)
	if err != nil {
		return 0, nil, err
	}
	return limits.RelaySessionsPerMonth, &limits.RelayAllocationsPerNode, nil
}

// monthStart is the UTC first-of-month key for the usage row.
func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func crossed80(sessions, allowance int64) bool {
	return sessions*100 >= allowance*80
}

func crossed100(sessions, allowance int64) bool {
	return sessions >= allowance
}

type warningEmail struct {
	subject, body string
}

func warn80Email(sessions, allowance int64) warningEmail {
	return warningEmail{
		subject: "Your GG Scale relay usage is at 80% of this month's allowance",
		body: fmt.Sprintf("Your Account Tenant's managed relay has used %d of its %d relay sessions for this month.\n\n"+
			"Once the allowance is exhausted, new relay sessions are refused until it resets on the 1st; "+
			"sessions already connected are never dropped. Request a tier upgrade from Account Tenant settings to raise the allowance.",
			sessions, allowance),
	}
}

func warn100Email(allowance int64) warningEmail {
	return warningEmail{
		subject: "Your GG Scale relay allowance for this month is used up",
		body: fmt.Sprintf("Your Account Tenant's managed relay has reached its monthly allowance of %d relay sessions.\n\n"+
			"New relay sessions are refused until the allowance resets on the 1st; sessions already connected "+
			"are never dropped. Request a tier upgrade from Account Tenant settings to raise the allowance.",
			allowance),
	}
}

// sendWarning emails the tenant's owner/admins, mirroring the storage-quota
// notice pattern. Failures are logged, never surfaced to the caller: the
// credential issuance itself already succeeded.
func (m *Meter) sendWarning(ctx context.Context, tenantID int64, email warningEmail) {
	if m.mailer == nil || m.mailFrom == "" {
		slog.WarnContext(ctx, "relay meter: allowance warning (no mailer configured)",
			"tenant_id", tenantID, "subject", email.subject)
		return
	}
	var emails []string
	if err := m.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var e error
		emails, e = sqlcgen.New(tx).ListTenantAdminEmails(ctx, tenantID)
		return e
	}); err != nil {
		slog.ErrorContext(ctx, "relay meter: list admin emails", "err", err, "tenant_id", tenantID)
		return
	}
	if len(emails) == 0 {
		return
	}
	if err := m.mailer.Send(ctx, mailer.Message{
		From: m.mailFrom, To: emails, Subject: email.subject, Body: email.body,
	}); err != nil {
		slog.ErrorContext(ctx, "relay meter: warning mailer", "err", err, "tenant_id", tenantID)
	}
}
