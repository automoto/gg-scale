package httpapi

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
)

// defaultTenantWritesMaxParallel is the default of TENANT_WRITES_MAX_PARALLEL.
const defaultTenantWritesMaxParallel = 8

// tenantTx is Pool.Q for a transaction that changes the counters of its tenant.
func (d Deps) tenantTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tenantID, err := db.TenantFromContext(ctx)
	if err != nil {
		return err
	}
	return d.Pool.Q(d.tenantWrites.Context(ctx, tenantID), fn)
}

// signInTx runs fn in a transaction. Only a sign-in that makes a player changes
// the counters of the tenant, so fn runs first in a plain transaction, and
// again in a tenantTx when it returns errPlayerIsNew.
func (d Deps) signInTx(ctx context.Context, fn func(tx pgx.Tx, create bool) error) error {
	err := d.Pool.Q(ctx, func(tx pgx.Tx) error { return fn(tx, false) })
	if !errors.Is(err, errPlayerIsNew) {
		return err
	}
	return d.tenantTx(ctx, func(tx pgx.Tx) error { return fn(tx, true) })
}
