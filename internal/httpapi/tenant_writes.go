package httpapi

import (
	"cmp"
	"context"
	"errors"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
)

// defaultTenantWritesMaxParallel is the default of TENANT_WRITES_MAX_PARALLEL.
const defaultTenantWritesMaxParallel = 8

// tenantWrites limits the transactions that change the counters of one tenant.
// They wait for each other on the tenant row. A request takes its place before
// a database connection, so the requests of one tenant cannot hold all
// connections while they wait, for example during a purge.
type tenantWrites struct {
	limit  int
	places sync.Map // tenant ID to chan struct{}
}

func newTenantWrites(limit int) *tenantWrites {
	return &tenantWrites{limit: cmp.Or(limit, defaultTenantWritesMaxParallel)}
}

// signIn runs fn in a transaction. Only a sign-in that makes a player changes
// the counters, so fn runs first without a place, and again with one when it
// returns errPlayerIsNew.
func (w *tenantWrites) signIn(ctx context.Context, pool *db.Pool, fn func(tx pgx.Tx, create bool) error) error {
	err := pool.Q(ctx, func(tx pgx.Tx) error { return fn(tx, false) })
	if !errors.Is(err, errPlayerIsNew) {
		return err
	}
	return w.run(ctx, pool, func(tx pgx.Tx) error { return fn(tx, true) })
}

// run runs fn in a transaction, like pool.Q, when a place is free.
func (w *tenantWrites) run(ctx context.Context, pool *db.Pool, fn func(pgx.Tx) error) error {
	tenantID, err := db.TenantFromContext(ctx)
	if err != nil {
		return err
	}
	v, _ := w.places.LoadOrStore(tenantID, make(chan struct{}, w.limit))
	places := v.(chan struct{})
	select {
	case places <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-places }()
	return pool.Q(ctx, fn)
}
